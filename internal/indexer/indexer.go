package indexer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/ozgurulukir/seek/internal/chunk"
	"github.com/ozgurulukir/seek/internal/config"
	"github.com/ozgurulukir/seek/internal/embed"
	"github.com/ozgurulukir/seek/internal/extractor"
	"github.com/ozgurulukir/seek/internal/extractor/builtin"
	"github.com/ozgurulukir/seek/internal/extractor/xberg"
	"github.com/ozgurulukir/seek/internal/semantic"
	"github.com/ozgurulukir/seek/internal/source"
	"github.com/ozgurulukir/seek/internal/store"
)

// Logger allows the indexer to emit progress without hardcoding fmt.Printf
type Logger interface {
	Printf(format string, v ...interface{})
}

type defaultLogger struct{}

func (l defaultLogger) Printf(format string, v ...interface{}) {
	fmt.Printf(format, v...)
}

type Indexer struct {
	cfg    *config.AppConfig
	db     *store.Store
	writer IndexWriter
	log    Logger
	// mu guards the lazily resolved semantic caches below. Sync runs
	// sequentially today; the lock keeps a future parallel sync/backfill on
	// one shared Indexer from silently racing on the memoized provider
	// resolution (review 2026-09-17 L12).
	mu       sync.Mutex
	resolver ExtractorResolver
	// sem* cache the resolved semantic provider. Resolution (offline gate +
	// one health check) happens at most once per indexer instance; handlers
	// run sequentially.
	semChecked bool
	semClient  semantic.Provider
	// semState is the lazy recorder owning every documents.semantic_* write
	// (see semantic_state.go). It holds the memoized enrichment identity
	// basis, so the sync path health-checks the service once per instance
	// instead of once per document; WithSemanticProvider resets it so
	// provider swaps recompute the identity.
	semState *semanticStateRecorder
	// enricher is the document-finalization seam all handlers route fast
	// fields through. Defaults to the config-backed indexerEnricher; inject
	// via WithEnricher.
	enricher DocumentEnricher
}

func New(cfg *config.AppConfig, db *store.Store) *Indexer {
	return NewWithDependencies(cfg, db, NewConfigExtractorResolver(cfg), db)
}

// NewWithDependencies is the composition-root constructor. The legacy New
// convenience constructor remains for package callers and tests, while the
// runtime supplies extractor and writer dependencies explicitly.
func NewWithDependencies(cfg *config.AppConfig, db *store.Store, resolver ExtractorResolver, writer IndexWriter) *Indexer {
	idx := &Indexer{
		cfg:      cfg,
		db:       db,
		writer:   writer,
		log:      defaultLogger{},
		resolver: resolver,
	}
	idx.enricher = &indexerEnricher{idx: idx}
	return idx
}

// WithExtractorResolver injects backend construction so the indexer does not
// need to know how the composition root obtains extractors.
func (idx *Indexer) WithExtractorResolver(resolver ExtractorResolver) *Indexer {
	idx.resolver = resolver
	return idx
}

// WithEnricher injects the document-finalization seam. The default is the
// config-backed enricher that lazily resolves the semantic provider; tests
// and composition roots may substitute a fake.
func (idx *Indexer) WithEnricher(enricher DocumentEnricher) *Indexer {
	idx.enricher = enricher
	return idx
}

// WithSemanticProvider injects the semantic tag provider directly, marking
// the lazy resolution as already done. Tests substitute a fake provider via
// this hook instead of running a real service; the production path resolves
// the provider from config on first use.
func (idx *Indexer) WithSemanticProvider(p semantic.Provider) *Indexer {
	idx.mu.Lock()
	idx.semChecked = true
	idx.semClient = p
	// Reset the semantic-state recorder so a swapped provider is
	// re-identity-checked and no stale basis survives the swap.
	idx.semState = nil
	idx.mu.Unlock()
	return idx
}

func (idx *Indexer) chunkSize() (int, int) {
	if idx.cfg == nil {
		return 0, 0
	}
	return idx.cfg.Config.Chunk.MaxSize, idx.cfg.Config.Chunk.Overlap
}

// extractorFor resolves the extractor to use for a collection by delegating
// to the injected resolver, which owns the full precedence rule (override →
// per-collection backend → config default; see extractor.go).
func (idx *Indexer) extractorFor(col *store.Collection) (extractor.Extractor, error) {
	if idx.resolver == nil {
		return nil, fmt.Errorf("extractor resolver is not configured")
	}
	return idx.resolver.Resolve(col)
}

// BackendRefusal reports the deterministic, configuration-level refusal for a
// backend, or nil when the backend can be constructed under the current
// config. This is the pure check (no construction, no network) behind the
// refusal NewExtractor raises at build time, so callers that must decide
// before persisting a collection row (seek add --backend) can pre-flight it:
// persisting a collection whose backend can never resolve would strand every
// later sync of it.
//
// The xberg backend extracts rich documents by POSTing their contents to the
// xberg HTTP service — external data flow even when that service runs on
// localhost. privacy.offline_only forbids every network call, so the backend
// is refused outright rather than silently shipping document text over the
// wire (review finding: the offline guarantee previously did not cover this
// path).
func BackendRefusal(cfg *config.AppConfig, backend string) error {
	if cfg == nil || backend != "xberg" || !cfg.Config.OfflineOnly() {
		return nil
	}
	target := cfg.Config.Extractor.XbergBaseURL
	if target == "" {
		target = config.DefaultXbergBaseURL
	}
	return fmt.Errorf("offline_only is enabled: the xberg extractor sends document contents to %q; use --backend builtin (or disable offline_only)", target)
}

// NewExtractor builds the extractor named by backend. An empty backend selects
// the config default. It lives here (not in the extractor package) to avoid an
// import cycle: both backends import extractor for the interface, so the
// constructor that picks between them must sit above them. For xberg it uses
// NewWithHealthCheck so an unreachable server fails fast at sync start rather
// than silently marking every file unsupported.
func NewExtractor(cfg *config.AppConfig, backend string) (extractor.Extractor, error) {
	if backend == "" {
		backend = cfg.Config.Extractor.Backend
	}
	var ocr extractor.OCR
	if cfg.Config.CanUseOCR() {
		ocr = embed.NewOCRClient(cfg.Config.OCR.BaseURL, cfg.Config.OCR.APIKey, cfg.Config.OCR.Model, cfg.Config.OCR.MaxTokens)
	}
	switch backend {
	case "", "builtin":
		return builtin.New(ocr, cfg.CacheDir), nil
	case "xberg":
		if err := BackendRefusal(cfg, backend); err != nil {
			return nil, err
		}
		return xberg.NewWithHealthCheck(cfg.Config.Extractor, cfg.CacheDir)
	default:
		return nil, fmt.Errorf("unknown extractor backend %q (want builtin or xberg)", backend)
	}
}

// syncRun carries the per-operation state one sync pass needs: its caller
// context, logger, persistence writer, and report accounting. It is
// constructed once per sync at the dispatch entry (SyncCollectionWithReport)
// and travels through HandlerDeps, so handlers read every per-operation value
// from the run instead of the shared Indexer instance. The Indexer keeps only
// config-level state (config, store, writer, logger, extractor resolver, and
// the memoized semantic caches).
type syncRun struct {
	idx    *Indexer
	ctx    context.Context
	log    Logger
	writer IndexWriter
	report SyncReport
}

// newRun builds a syncRun for one operation. A nil log inherits the
// instance logger (which itself defaults to defaultLogger); the writer
// always comes from the instance, which owns the persistence seam.
func (idx *Indexer) newRun(ctx context.Context, log Logger) *syncRun {
	if ctx == nil {
		ctx = context.Background()
	}
	idx.mu.Lock()
	if log == nil {
		log = idx.log
	}
	writer := idx.writer
	idx.mu.Unlock()
	if log == nil {
		log = defaultLogger{}
	}
	return &syncRun{idx: idx, ctx: ctx, log: log, writer: writer}
}

func (run *syncRun) warnf(format string, v ...interface{}) {
	run.report.Warnings++
	run.log.Printf(format, v...)
}

// warnExtraction logs the non-fatal warnings an extractor attached to a
// successful Result (e.g. per-page OCR failures on scanned PDFs). Each one
// counts toward the sync summary so partial extraction stays visible.
func (run *syncRun) warnExtraction(path string, res extractor.Result) {
	for _, w := range res.Warnings {
		run.warnf("  WARN: extract %s: %s\n", path, w)
	}
}

func (run *syncRun) addReport(report SyncReport) {
	run.report.add(report)
}

func (run *syncRun) addSyncFailure(path, kind, errMsg string) {
	run.report.Errors = append(run.report.Errors, SyncFailure{Path: path, Kind: kind, Error: errMsg})
}

func (run *syncRun) recordFailure(path, kind string, err error) {
	if err == nil {
		return
	}
	run.addSyncFailure(path, kind, err.Error())
}

// failFile is the shared per-file failure path: one WARN line (counted
// toward the sync summary) plus one SyncReport.Errors entry. Callers
// count the file as failed and continue with the next file.
func (run *syncRun) failFile(path, kind, stage string, err error) {
	run.warnf("  WARN: %s %s: %v\n", stage, path, err)
	run.recordFailure(path, kind, err)
}

// snapshot returns a copy of the run's report so callers cannot observe later
// mutation of the Errors slice.
func (run *syncRun) snapshot() SyncReport {
	report := run.report
	report.Errors = append([]SyncFailure(nil), report.Errors...)
	return report
}

// WithLogger injects the logger used for sync progress and WARN lines.
// Construction-time wiring: the composition root (and tests silencing noise)
// set it once; per-operation logging goes through the syncRun built from this
// logger at the sync entry.
func (idx *Indexer) WithLogger(l Logger) *Indexer {
	if l == nil {
		l = defaultLogger{}
	}
	idx.mu.Lock()
	idx.log = l
	idx.mu.Unlock()
	return idx
}

func (idx *Indexer) SyncCollection(col *store.Collection) error {
	return idx.SyncCollectionContext(context.Background(), col)
}

// SyncCollectionContext syncs one collection with the supplied cancellation
// context. The compatibility method above keeps existing command/test call
// sites source-compatible during the runtime migration.
func (idx *Indexer) SyncCollectionContext(ctx context.Context, col *store.Collection) error {
	_, err := idx.SyncCollectionWithReport(ctx, col, nil)
	return err
}

// SyncCollectionWithReport syncs one collection and returns structured
// accounting alongside the compatibility error result. The log carries the
// caller's logger for this pass (nil inherits the instance logger); the
// context, writer, and report accounting travel on the per-pass syncRun.
func (idx *Indexer) SyncCollectionWithReport(ctx context.Context, col *store.Collection, log Logger) (SyncReport, error) {
	if col == nil {
		report := SyncReport{Failed: 1}
		report.Errors = append(report.Errors, SyncFailure{Kind: "invalid_collection", Error: "nil collection"})
		return report, fmt.Errorf("sync collection: nil collection")
	}
	run := idx.newRun(ctx, log)
	run.report.Collection = col.Name
	h, ok := syncHandlers[col.Type]
	if !ok {
		run.addSyncFailure("", "unsupported_collection", fmt.Sprintf("unknown collection type: %s", col.Type))
		run.report.Unsupported++
		return run.snapshot(), fmt.Errorf("unknown collection type: %s", col.Type)
	}
	err := h.Sync(run.ctx, &HandlerDeps{Indexer: idx, Run: run}, col)
	if err != nil {
		run.report.Failed++
		run.addSyncFailure("", "collection", err.Error())
	}
	return run.snapshot(), err
}

// ConversationBatch is the normalized output of Claude/Codex parsers. The
// format-specific message types stop at the parser adapter; the shared sync
// path only handles the text, title, session identity, and saved images it
// needs to persist.
type ConversationBatch struct {
	Text      string
	Title     string
	SessionID string
	Images    []source.ConversationImage
	// ImageIssues carries the images a parser recognized but could not
	// materialize (undecodable data, unsavable file). The transcript still
	// indexes, so they surface as warnings and report entries, not failures.
	ImageIssues []source.ScanIssue
}

// syncConversation abstracts the heavily duplicated logic between Claude and Codex
func (idx *Indexer) syncConversation(
	run *syncRun,
	col *store.Collection,
	scanFiles func() ([]source.ConversationFile, []source.ScanIssue, error),
	parseFile func(path string, fromLine int) (ConversationBatch, error),
	getTitle func(sessionID, defaultTitle string) string,
) error {
	files, scanIssues, err := scanFiles()
	if err != nil {
		return err
	}

	diskPaths := make(map[string]bool, len(files))
	for _, f := range files {
		diskPaths[f.Path] = true
	}
	if err := idx.cleanupOrphansAfterScan(run, col, scanIssues, diskPaths, "conversations"); err != nil {
		return err
	}

	var indexed, skipped, totalImages, failed int
	failed += len(scanIssues)
	defer func() { run.addReport(SyncReport{Indexed: indexed, Skipped: skipped, Failed: failed}) }()

	for _, f := range files {
		if err := run.ctx.Err(); err != nil {
			return err
		}
		// Skip on content hash, not mtime alone: an in-place edit that keeps
		// the timestamp must still re-index. skipUnchanged also refreshes the
		// stored mtime for genuinely unchanged files so cursors stay fresh,
		// and hands back the loaded document so the delta path below never
		// re-fetches the same row.
		existing, unchanged, err := idx.skipUnchanged(run, col, f.Path, f.ContentHash, f.Mtime)
		if err != nil {
			if ctxErr := run.ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			run.failFile(f.Path, "persistence", "skip check", err)
			failed++
			continue
		}
		if unchanged {
			skipped++
			continue
		}

		lineCount, err := source.CountLinesContext(run.ctx, f.Path)
		if err != nil {
			if ctxErr := run.ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			run.failFile(f.Path, "scan", "count lines", err)
			failed++
			continue
		}
		// Conversation files are expected to be append-only: a file that
		// shrank (or has the same line count) was truncated or edited in
		// place, so the incremental path below cannot reconstruct its
		// content from the delta. Fall through to a full re-parse
		// (fromLine = 0), which replaces FTS and re-chunks the whole file,
		// keeping the index in sync with what is actually on disk.
		fromLine := 0
		if existing != nil && existing.LineCount < lineCount {
			fromLine = existing.LineCount
		}

		batch, err := parseFile(f.Path, fromLine)
		if err != nil {
			if ctxErr := run.ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			run.failFile(f.Path, "scan", "parse", err)
			failed++
			continue
		}

		// Images the parser recognized but could not materialize are
		// sub-file partial loss: the transcript itself still indexes, so
		// surface them as a warning and a report entry without counting the
		// file as failed.
		if len(batch.ImageIssues) > 0 {
			dropErr := droppedImageError(batch.ImageIssues)
			run.warnf("  WARN: images %s: %v\n", f.Path, dropErr)
			run.recordFailure(f.Path, "images", dropErr)
		}

		if batch.Text == "" && len(batch.Images) == 0 {
			if err := idx.pruneEmptyConversationBatch(run, existing, fromLine, f.Path, f.Mtime); err != nil {
				return err
			}
			// An append that carried no parseable content still changed the
			// file's bytes. Record the new hash too, or the hash-based skip
			// would re-parse this file on every subsequent sync.
			if existing != nil && fromLine > 0 {
				if err := idx.db.UpdateDocumentContentHashAndLineCountContext(run.ctx, existing.ID, f.ContentHash, lineCount); err != nil {
					if ctxErr := run.ctx.Err(); ctxErr != nil {
						return ctxErr
					}
					run.failFile(f.Path, "persistence", "update content hash", err)
					failed++
					continue
				}
			}
			skipped++
			continue
		}

		title := conversationTitle(f.Path, batch, fromLine, getTitle)

		// On an append, new chunks must continue after the seqs from the
		// previous sync and their line spans must be offset into the full
		// file — the parser only saw lines after fromLine, so both its
		// chunk text and its line numbers are relative to the delta.
		baseSeq, err := idx.conversationBaseSeq(run, existing, fromLine, f.Path)
		if err != nil {
			if ctxErr := run.ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			run.warnf("  WARN: %v\n", err)
			run.recordFailure(f.Path, "persistence", err)
			failed++
			continue
		}
		maxSize, _ := idx.chunkSize()
		text := batch.Text
		indexChunks, _ := buildConversationChunks(batch, baseSeq, fromLine, maxSize)
		totalImages += len(batch.Images)

		request := store.DocumentIndex{
			CollectionID: col.ID,
			Path:         f.Path,
			Title:        title,
			ContentHash:  f.ContentHash,
			Mtime:        f.Mtime,
			LineCount:    lineCount,
			FTSContent:   text,
			Chunks:       indexChunks,
		}
		// Enrich on both the initial and the append write. On an append the
		// enricher must see the already-indexed chunks too, so the semantic
		// fields describe the whole conversation rather than just the delta
		// and the fingerprint below tracks the full content.
		enrichChunks := indexChunks
		if fromLine > 0 && text != "" {
			prior, loadErr := idx.db.ListChunksForDocumentContext(run.ctx, existing.ID)
			if loadErr != nil {
				if ctxErr := run.ctx.Err(); ctxErr != nil {
					return ctxErr
				}
				run.failFile(f.Path, "persistence", "load chunks", loadErr)
				failed++
				continue
			}
			enrichChunks = append(prior, indexChunks...)
		}
		if text != "" {
			request.FastFields = idx.enricher.Enrich(run, col.Type, f.Path, nil, enrichChunks)
		}
		docID, err := idx.writeConversationDocument(run, request, fromLine)
		if err != nil {
			if ctxErr := run.ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			run.failFile(f.Path, "persistence", "index", err)
			failed++
			continue
		}
		// The document is committed; count it before recording auxiliary
		// semantic state so a cancellation below cannot undercount the report.
		indexed++
		if text != "" {
			if err := idx.recordSemanticSyncState(run, col.Type, docID, request.FastFields, enrichChunks); err != nil {
				if ctxErr := run.ctx.Err(); ctxErr != nil {
					return ctxErr
				}
				run.warnf("  WARN: record semantic state %s: %v\n", f.Path, err)
			}
		}
	}

	run.log.Printf("  Synced: %d indexed, %d unchanged", indexed, skipped)
	if totalImages > 0 {
		run.log.Printf(", %d images", totalImages)
	}
	if failed > 0 {
		run.log.Printf(", %d failed", failed)
	}
	run.log.Printf("\n")
	return nil
}

// maxDroppedImageReasons caps how many per-image reasons a dropped-image
// report lists. A transcript whose image cache is unwritable fails every
// image the same way, and the WARN line and report entry must stay readable.
const maxDroppedImageReasons = 5

// droppedImageError summarizes the images a transcript parse recognized but
// could not materialize: the count covers every dropped image, the listed
// reasons only the first few.
func droppedImageError(issues []source.ScanIssue) error {
	reasons := make([]string, 0, min(len(issues), maxDroppedImageReasons))
	for i, issue := range issues {
		if i == maxDroppedImageReasons {
			reasons = append(reasons, fmt.Sprintf("and %d more", len(issues)-i))
			break
		}
		reasons = append(reasons, issue.Err.Error())
	}
	return fmt.Errorf("%d image(s) dropped: %s", len(issues), strings.Join(reasons, "; "))
}

// conversationTitle resolves the document title: the parser-provided title
// wins on a full parse (append deltas carry no title), the file's base name
// is the fallback, and the format-specific session-title lookup has the
// final say when present.
func conversationTitle(path string, batch ConversationBatch, fromLine int, getTitle func(sessionID, defaultTitle string) string) string {
	title := filepath.Base(path)
	if fromLine == 0 && batch.Title != "" {
		title = batch.Title
	}
	if getTitle != nil {
		title = getTitle(batch.SessionID, title)
	}
	return title
}

// pruneEmptyConversationBatch handles a parse that produced no content. A
// full re-parse that yields nothing means the file no longer contains
// parseable content (e.g. truncated to empty or to metadata-only lines):
// remove the stale document so its FTS entry and chunks go with it,
// mirroring deleted files. An append that produced no new content only
// records the mtime so subsequent syncs skip the file without re-parsing.
func (idx *Indexer) pruneEmptyConversationBatch(run *syncRun, existing *store.Document, fromLine int, path string, mtime float64) error {
	if existing == nil {
		return nil
	}
	if fromLine == 0 {
		if err := idx.db.DeleteDocumentContext(run.ctx, existing.ID); err != nil {
			return fmt.Errorf("delete empty document %s: %w", path, err)
		}
		return nil
	}
	if err := idx.db.UpdateDocumentMtimeContext(run.ctx, existing.ID, mtime); err != nil {
		return fmt.Errorf("update mtime %s: %w", path, err)
	}
	return nil
}

// conversationBaseSeq returns the sequence number append chunks continue
// from. A missing prior document state (the row vanished since the mtime
// check) is an error, not a silent full re-parse: the delta text must not
// be written under a wrong sequence numbering.
func (idx *Indexer) conversationBaseSeq(run *syncRun, existing *store.Document, fromLine int, path string) (int, error) {
	if fromLine == 0 {
		return 0, nil
	}
	if existing == nil {
		return 0, fmt.Errorf("append %s: document state is missing", path)
	}
	ms, err := idx.db.MaxChunkSeqContext(run.ctx, existing.ID)
	if err != nil {
		return 0, fmt.Errorf("chunk seq %s: %w", path, err)
	}
	return ms + 1, nil
}

// buildConversationChunks chunks the batch text and appends its saved images
// as image chunks. On an append (fromLine > 0) the parser only saw lines
// after fromLine, so chunk line spans are offset to index into the full
// file. Returns the index chunks and the next free sequence number.
func buildConversationChunks(batch ConversationBatch, baseSeq, fromLine, maxSize int) ([]store.IndexChunk, int) {
	nextSeq := baseSeq
	var indexChunks []store.IndexChunk
	if batch.Text != "" {
		chunks := chunk.ChunkConversation(batch.Text, maxSize)
		for i := range chunks {
			chunks[i].Seq = baseSeq + i
			if fromLine > 0 {
				chunks[i].StartLine += fromLine
				chunks[i].EndLine += fromLine
			}
			indexChunks = append(indexChunks, store.IndexChunk{
				Seq:       chunks[i].Seq,
				Content:   chunks[i].Content,
				StartLine: chunks[i].StartLine,
				EndLine:   chunks[i].EndLine,
			})
		}
		nextSeq = baseSeq + len(chunks)
	}
	for _, img := range batch.Images {
		indexChunks = append(indexChunks, store.IndexChunk{
			Seq:       nextSeq,
			Content:   img.Context,
			ChunkType: store.ChunkTypeImage,
			ImagePath: img.SavedPath,
		})
		nextSeq++
	}
	return indexChunks, nextSeq
}

// writeConversationDocument persists a conversation document: a full parse
// replaces the document wholesale (FTS, chunks, fast fields); an append
// extends it without touching existing chunks.
func (idx *Indexer) writeConversationDocument(run *syncRun, request store.DocumentIndex, fromLine int) (int64, error) {
	if fromLine == 0 {
		return run.writer.UpsertAndReplaceIndex(run.ctx, request)
	}
	return run.writer.UpsertAndAppendIndex(run.ctx, request)
}

// cleanupOrphans deletes every document of colID whose path is not in
// livePaths. A nil livePaths deletes all documents (full-reindex path).
// The returned error comes from ListDocumentPaths; callers that treat
// cleanup as best-effort may ignore it (removed is 0 then). label is used
// in the log line "Removed %d stale <label>"; an empty label disables logging.
func (idx *Indexer) cleanupOrphans(run *syncRun, colID int64, livePaths map[string]bool, label string) (int, error) {
	removed, err := idx.db.DeleteOrphansContext(run.ctx, colID, livePaths)
	if err != nil {
		return 0, err
	}
	if removed > 0 && label != "" {
		run.log.Printf("  Removed %d stale %s\n", removed, label)
	}
	return removed, nil
}

// safeCleanupOrphans guards cleanupOrphans against data loss from scans of an
// unavailable scan root. The source files are the source of truth, so a
// legitimate scan of an existing directory that yields no live files (e.g. the
// user deleted every file) must still purge so the index reflects the deletion.
// The guard therefore only requires that the scan root still exists as a
// directory; this catches unmounted/renamed/missing roots and a file-instead-
// of-dir root, which are the cases where an empty scan is suspicious. A nil
// livePaths keeps the explicit full-purge semantics of cleanupOrphans (used by
// reindex).
func (idx *Indexer) safeCleanupOrphans(run *syncRun, col *store.Collection, livePaths map[string]bool, label string) (int, error) {
	// Explicit full purge (e.g. reindex): keep the old behaviour.
	if livePaths == nil {
		return idx.cleanupOrphans(run, col.ID, nil, label)
	}
	info, err := os.Stat(col.Path)
	if err != nil {
		run.warnf("  WARN: skipping orphan cleanup for %q: scan root unavailable: %v\n", col.Name, err)
		return 0, nil
	}
	if !info.IsDir() {
		run.warnf("  WARN: skipping orphan cleanup for %q: scan root is not a directory: %s\n", col.Name, col.Path)
		return 0, nil
	}
	return idx.cleanupOrphans(run, col.ID, livePaths, label)
}

// cleanupOrphansAfterScan owns the scan-completeness gate every format handler
// must apply before orphan cleanup: a scan that could not enumerate a file
// leaves it out of the seen set, so trusting that set would delete the
// document of a file that still exists on disk (a conversation transcript
// excluded by a hash failure deleted its indexed document until this gate
// lived here). The issues are warned and recorded here, next to the decision
// they invalidate; a complete scan cleans up as usual.
func (idx *Indexer) cleanupOrphansAfterScan(run *syncRun, col *store.Collection, scanIssues []source.ScanIssue, livePaths map[string]bool, label string) error {
	if len(scanIssues) > 0 {
		for _, issue := range scanIssues {
			run.warnf("  WARN: scan %s: %v\n", issue.Path, issue.Err)
			run.recordFailure(issue.Path, "scan", issue.Err)
		}
		return nil
	}
	if _, err := idx.safeCleanupOrphans(run, col, livePaths, label); err != nil {
		return fmt.Errorf("cleanup %s: %w", label, err)
	}
	return nil
}

func toIndexChunks(chunks []chunk.Chunk, withLines bool) []store.IndexChunk {
	out := make([]store.IndexChunk, 0, len(chunks))
	for _, c := range chunks {
		indexed := store.IndexChunk{Seq: c.Seq, Content: c.Content}
		if withLines {
			indexed.StartLine = c.StartLine
			indexed.EndLine = c.EndLine
		}
		out = append(out, indexed)
	}
	return out
}

func (idx *Indexer) cleanupStaleCodeDocuments(run *syncRun, col *store.Collection, files []source.CodeFileInfo) error {
	diskPaths := make(map[string]bool, len(files))
	for _, f := range files {
		diskPaths[f.Path] = true
	}
	_, err := idx.safeCleanupOrphans(run, col, diskPaths, "documents")
	return err
}
