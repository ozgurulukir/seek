// Package pipeline unifies the sync → embed → vector-index flow so callers
// (stop hooks, the service timer, `seek sync`) drive one process and one
// store handle instead of two.
//
// The historical design spawned `seek sync` and then `seek embed` as
// separate child processes, each re-opening the store and re-taking the
// lock. That left a window where freshly synced chunks were unsearchable via
// vector search, doubled WAL lock contention, and made the keyword-only
// degradation path (no embedding key configured) awkward: the embed child
// would hard-fail with an exit code while sync had already succeeded.
//
// M4 collapses this: EmbedPending runs inside the same process/store the
// indexer already used, and a missing embedding capability degrades to a
// single WARN line instead of a process failure.
package pipeline

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/ozgurulukir/seek/internal/config"
	"github.com/ozgurulukir/seek/internal/embed"
	"github.com/ozgurulukir/seek/internal/indexer"
	"github.com/ozgurulukir/seek/internal/store"
)

// Logger is the minimal output surface the pipeline needs. The command layer
// supplies os.Stdout; tests capture it.
type Logger interface {
	Printf(format string, args ...any)
}

// Mode is the resolved embedding path for one pass. It is produced by
// SelectMode from the config embedding.mode plus the CLI --realtime/--batch
// overrides and the provider capability contract.
type Mode string

const (
	// ModeAuto is the config default; SelectMode resolves it to realtime.
	ModeAuto Mode = "auto"
	// ModeRealtime uses the synchronous /embeddings endpoint (a "realtime
	// request batch").
	ModeRealtime Mode = "realtime"
	// ModeBatch uses the async provider batch (Files + Batch API). It is only
	// valid when the provider declares AsyncBatch support.
	ModeBatch Mode = "batch"
)

// SelectMode resolves the effective embedding mode from the config value, the
// CLI overrides, and the provider capability contract. It is the single
// selection path shared by `seek embed` and `seek sync`.
//
// Rules:
//   - --realtime and --batch are mutually exclusive (validation error).
//   - A CLI flag overrides the config value.
//   - batch requires AsyncBatch capability and fails before any content is
//     fetched or any /files request is made.
//   - realtime requires RealtimeEmbeddings capability.
//   - auto (the default) resolves to realtime.
func SelectMode(cfgMode string, realtime, batch bool, caps embed.Capabilities) (Mode, string, error) {
	if realtime && batch {
		return "", "", fmt.Errorf("--realtime and --batch are mutually exclusive")
	}
	if realtime {
		if !caps.RealtimeEmbeddings {
			return "", "", fmt.Errorf("realtime embeddings are not supported by this provider")
		}
		return ModeRealtime, "forced by --realtime", nil
	}
	if batch {
		if !caps.AsyncBatch {
			return "", "", fmt.Errorf("async provider batch is not supported by this provider (provider kind %s); use realtime mode or a provider that exposes the Files/Batch API", providerKindLabel(caps))
		}
		return ModeBatch, "forced by --batch", nil
	}
	switch cfgMode {
	case "", string(ModeAuto):
		return ModeRealtime, "auto: provider defaults to realtime", nil
	case string(ModeRealtime):
		if !caps.RealtimeEmbeddings {
			return "", "", fmt.Errorf("embedding.mode=realtime requires a provider with realtime embeddings")
		}
		return ModeRealtime, "config embedding.mode=realtime", nil
	case string(ModeBatch):
		if !caps.AsyncBatch {
			return "", "", fmt.Errorf("embedding.mode=batch requires a provider with async batch support (provider kind %s); use realtime mode or a provider that exposes the Files/Batch API", providerKindLabel(caps))
		}
		return ModeBatch, "config embedding.mode=batch", nil
	default:
		return "", "", fmt.Errorf("invalid embedding.mode %q (want auto|realtime|batch)", cfgMode)
	}
}

// providerKindLabel is a best-effort human label for the capability contract.
// The provider bundle does not carry its kind, so the label is derived from
// the capability flags.
func providerKindLabel(caps embed.Capabilities) string {
	if caps.AsyncBatch {
		return "hosted"
	}
	return "local/generic"
}

// Options controls one EmbedPending pass.
type Options struct {
	// Force re-embeds every chunk instead of only pending ones.
	Force bool
	// Realtime forces the realtime request batch (overrides config
	// embedding.mode). Mutually exclusive with Batch.
	Realtime bool
	// Batch forces the async provider batch (overrides config
	// embedding.mode). Mutually exclusive with Realtime.
	Batch bool
	// Type restricts embedding to collections of this type ("" = all).
	Type string
	// CollectionID restricts embedding to one collection. A zero value means
	// all collections, which is the behaviour of `seek embed`.
	CollectionID int64
	// SkipEmbed keeps sync useful for keyword-only runs and is used by
	// --no-embed. The index step still runs through the same Pipeline.
	SkipEmbed bool
	// VectorIndex, when true, refreshes the HNSW index after embedding
	// (full rebuild on Force, incremental otherwise). Sync failures are
	// returned after being logged so callers can report an incomplete run.
	VectorIndex bool
}

// Pipeline is the deep sync-to-embedding module. Its small interface hides
// indexer orchestration, provider capability selection and vector refresh.
type Pipeline struct {
	cfg      *config.AppConfig
	db       *store.Store
	indexer  *indexer.Indexer
	provider embed.Provider
	// pageSize is the keyset page size for streaming pending chunks into the
	// embed passes (derived from Chunk.MaxSize by pendingPageSize; tests
	// shrink it to force page boundaries).
	pageSize int
	// batchSegmentSize / batchSegmentBytes bound one async provider batch
	// segment. The batch pass streams keyset pages and flushes a segment
	// when either bound is reached, so peak memory is one segment plus one
	// in-flight keyset page — not the whole pending set. Tests shrink both
	// to force segment boundaries.
	batchSegmentSize  int
	batchSegmentBytes int
}

// batchPendingChunkPage is the keyset page size for streaming pending chunks
// into the embed passes, aligned with the store's batch-500 convention.
const batchPendingChunkPage = 500

// Async-batch segment bounds. The count bound keeps one provider job's
// result payload comfortably under the embed client's 256 MiB download cap
// (embed.MaxBatchResponseBytes); the byte bound caps the upload payload for
// large-chunk configurations. A single chunk larger than the byte bound
// still forms its own segment.
//
// The count bound is dimension-aware: batchSegmentChunksForDimensions
// derives it from the configured embedding dimensions so a segment's result
// payload stays under half the download cap even at extreme dimensions
// (at ≤4096 dims the 2000-chunk maximum is unchanged). Residual: when the
// configured dimensions are omitted (dims == 0, meaning the provider
// default applies) the derivation assumes DefaultEmbeddingDimensions, so a
// provider returning more dimensions than requested can still trip the cap
// within one segment. That surfaces as a retryable provider error with the
// segment left pending — no corruption — but every segment would fail
// identically until the configured dimensions match the provider's output.
const (
	batchSegmentMaxChunks = 2000
	batchSegmentMaxBytes  = 8 << 20 // 8 MiB of chunk text per segment
)

// batchDownloadBytesPerFloat is a conservative estimate of the JSON bytes
// one embedding float occupies in a batch result download (a float32 in
// decimal text plus its separator), used to bound a segment's result
// payload by dimension.
const batchDownloadBytesPerFloat = 16

// batchSegmentChunksForDimensions derives the async-batch segment count
// bound from the configured embedding dimensions: half the embed client's
// download cap (2x headroom) divided by the estimated per-vector JSON size.
// At ≤4096 dims the result is batchSegmentMaxChunks (2000) unchanged;
// 8192 dims yields 1024 and 16384 yields 512. A non-positive dims means the
// provider default applies, so DefaultEmbeddingDimensions is assumed. The
// overflow guard keeps dims * batchDownloadBytesPerFloat from wrapping for
// absurd dimension values: such a config still forms one-chunk segments.
func batchSegmentChunksForDimensions(dims int) int {
	if dims <= 0 {
		dims = config.DefaultEmbeddingDimensions
	}
	budget := embed.MaxBatchResponseBytes / 2
	if dims > budget/batchDownloadBytesPerFloat {
		return 1
	}
	if byDims := budget / (dims * batchDownloadBytesPerFloat); byDims < batchSegmentMaxChunks {
		return byDims
	}
	return batchSegmentMaxChunks
}

// pendingPageSize derives the keyset page size from the configured chunk
// size so one in-flight page stays within roughly one segment's byte
// budget: peak pass memory is one segment plus one page, and the page is
// fetched whole before per-chunk byte accumulation begins. At the default
// Chunk.MaxSize (1000) the derivation leaves the page at
// batchPendingChunkPage (~500 KB); a 100 KiB MaxSize shrinks it to 81
// chunks (~8 MiB). MaxSize counts characters, so multi-byte text can
// exceed the budget by the UTF-8 expansion factor, and chunks persisted
// under a larger historical MaxSize are not bounded by the current value
// — the residual is at most one oversized page held in memory.
//
// The page size floors at 1: at Chunk.MaxSize >= 8 MiB (batchSegmentMaxBytes)
// the derivation yields 1, so the pass pays one keyset query per chunk and
// realtime batching degenerates to one chunk per page. That floor is
// deliberate — a page must hold at least one chunk to make progress — and
// the per-chunk query cost at such extreme chunk sizes is accepted rather
// than complicating the streaming loop.
func pendingPageSize(maxChunkSize int) int {
	if maxChunkSize <= 0 {
		return batchPendingChunkPage
	}
	if byBytes := batchSegmentMaxBytes / maxChunkSize; byBytes < batchPendingChunkPage {
		if byBytes < 1 {
			return 1
		}
		return byBytes
	}
	return batchPendingChunkPage
}

func New(cfg *config.AppConfig, db *store.Store, idx *indexer.Indexer, provider embed.Provider) *Pipeline {
	// Normalize typed-nil capabilities and default RealtimeEmbeddings so mode
	// selection sees a consistent capability contract regardless of how the
	// bundle was constructed.
	pageSize := batchPendingChunkPage
	batchSegmentSize := batchSegmentMaxChunks
	if cfg != nil {
		pageSize = pendingPageSize(cfg.Config.Chunk.MaxSize)
		batchSegmentSize = batchSegmentChunksForDimensions(cfg.Config.Embedding.Dimensions)
	}
	return &Pipeline{cfg: cfg, db: db, indexer: idx, provider: provider.NormalizeCapabilities(), pageSize: pageSize, batchSegmentSize: batchSegmentSize, batchSegmentBytes: batchSegmentMaxBytes}
}

// Sync indexes one collection and, unless disabled, embeds only the chunks
// produced by that collection in the same process and Store.
func (p *Pipeline) Sync(ctx context.Context, col *store.Collection, opts Options, log Logger) (indexer.SyncReport, error) {
	if p == nil || p.indexer == nil || p.db == nil {
		return indexer.SyncReport{}, fmt.Errorf("sync pipeline is not configured")
	}
	// Route indexer diagnostics (WARN/progress) to the caller's logger —
	// cmd supplies stderr — instead of the Indexer's stdout default
	// (review 2026-09-17 L15, silent-failure audit follow-up).
	report, err := p.indexer.SyncCollectionWithReport(ctx, col, log)
	if err != nil {
		return report, err
	}
	if opts.CollectionID == 0 && col != nil {
		opts.CollectionID = col.ID
	}
	if opts.SkipEmbed {
		return report, nil
	}
	if err := p.embedPendingContext(ctx, opts, log); err != nil {
		return report, err
	}
	return report, nil
}

// EmbedPendingContext runs one embedding pass with the provider owned by this
// pipeline, mirroring the semantics of `seek embed`: pending-chunk fetch,
// text/image split, the multimodal-vs-text client decision, and the
// vector-index sync. It is the single embedding entrypoint; callers construct
// the pipeline (New) and own its provider.
//
// A provider or persistence failure is returned after the completed prefix;
// chunks without an embedding remain pending and can be retried safely.
func (p *Pipeline) EmbedPendingContext(ctx context.Context, opts Options, log Logger) error {
	if p == nil {
		return fmt.Errorf("embedding pipeline is nil")
	}
	return p.embedPendingContext(ctx, opts, log)
}

// CountEmbeddablePending reports how many pending chunks in opts' scope the
// current embedding configuration is expected to embed, applying the same
// skip rules as the pass itself: image chunks are skipped without multimodal
// support, and the async provider batch is text-only. Reindex verification
// counts through this method so its "embedding rebuild incomplete" decision
// cannot drift from what the pass actually embeds.
func (p *Pipeline) CountEmbeddablePending(ctx context.Context, opts Options) (int, error) {
	if p == nil || p.cfg == nil || p.db == nil {
		return 0, fmt.Errorf("embedding pipeline is not configured")
	}
	mode, _, err := SelectMode(p.cfg.Config.Embedding.Mode, opts.Realtime, opts.Batch, p.provider.Capabilities)
	if err != nil {
		// The pass itself would have failed with this error, so the
		// verification that consults this count is unreachable then.
		return 0, err
	}
	total, images, err := p.db.CountChunksWithoutEmbeddingContext(ctx, opts.CollectionID, store.CollectionType(opts.Type), opts.Force)
	if err != nil {
		return 0, fmt.Errorf("count embeddable pending: %w", err)
	}
	if mode == ModeBatch || !p.cfg.Config.Embedding.IsMultimodal() {
		return total - images, nil
	}
	return total, nil
}

// embeddingSink is the per-pass destination for computed embeddings. A
// deferred pass (force with the vector index enabled) persists batches to
// SQLite only and publishes one complete graph at pass end via
// syncVectorIndexIfNeeded; an eager pass publishes every batch to the live
// graph through the store's replace-aware path. Naming the choice here
// keeps the Force&&VectorIndex decision in one constructor instead of a
// bool threaded through every embed helper.
type embeddingSink struct {
	db       *store.Store
	deferred bool
}

func newEmbeddingSink(db *store.Store, opts Options) embeddingSink {
	return embeddingSink{db: db, deferred: opts.Force && opts.VectorIndex}
}

// save routes one batch of computed embeddings to its store operation.
func (s embeddingSink) save(ctx context.Context, updates []store.ChunkEmbeddingUpdate) error {
	if s.deferred {
		return s.db.PersistChunkEmbeddingsBatchContext(ctx, updates)
	}
	return s.db.PublishChunkEmbeddingsBatchContext(ctx, updates)
}

// publishContext decides which context the pass-final vector-index publish
// runs under, and reports whether that context is detached from the caller's.
// A deferred pass that saved vectors owes the graph a publish whatever
// happens next: SQLite now holds vectors the graph never received, a later
// incremental sync never repairs IDs that are already in it, and a graph
// left stale is certified as current when the store closes — so the old
// vectors would keep serving until the next forced rebuild. The publish is
// therefore detached before any interrupt, not after one: deciding by the
// context's state here would leave open the interrupt that lands during the
// rebuild. The store's sync honors cancellation and discards its candidate,
// which ends the pass with every vector saved and none published.
// Eager passes and passes with nothing saved keep the caller's context.
//
// The detached context mirrors the store's cancel-proof restore path. The
// publish runs to completion: the caller's signal handler stays registered
// for the life of the process, so neither a second Ctrl-C nor a plain kill
// interrupts it. The candidate graph is built off-side and swapped in
// atomically, so a hard kill mid-rebuild still leaves the old graph
// untouched.
func publishContext(ctx context.Context, sink embeddingSink, saved int) (context.Context, bool) {
	if sink.deferred && saved > 0 {
		return context.WithoutCancel(ctx), true
	}
	return ctx, false
}

// publishSaved runs the pass-final vector-index publish for a pass that
// saved chunks, under the context publishContext chooses. It owns the
// interrupt messaging around a detached publish, so the user is told why
// the process keeps running after Ctrl-C: once before, when the interrupt
// already stopped the embedding, and once after, when it landed inside the
// publish of a pass that had otherwise completed.
func (p *Pipeline) publishSaved(ctx context.Context, opts Options, log Logger, sink embeddingSink, saved int) error {
	publishCtx, detached := publishContext(ctx, sink, saved)
	interruptedBefore := ctx.Err() != nil
	if detached && interruptedBefore {
		log.Printf("\n  publishing the %d chunk(s) saved before the interrupt; this step runs to completion\n", saved)
	}
	err := p.syncVectorIndexIfNeeded(publishCtx, opts, log)
	if detached && !interruptedBefore && err == nil && ctx.Err() != nil {
		log.Printf("\n  interrupted while publishing the vector index; the publish was completed\n")
	}
	return err
}

// chunkTexts projects chunks to their content for the embedding clients.
func chunkTexts(chunks []store.Chunk) []string {
	texts := make([]string, len(chunks))
	for i, ch := range chunks {
		texts[i] = ch.Content
	}
	return texts
}

func (p *Pipeline) embedPendingContext(ctx context.Context, opts Options, log Logger) error {
	cfg, db := p.cfg, p.db
	if err := ctx.Err(); err != nil {
		return err
	}
	if cfg == nil || db == nil {
		return fmt.Errorf("embedding pipeline is not configured")
	}
	if log == nil {
		log = stdoutLogger{w: io.Discard}
	}
	// Keyword-only degradation, decided up front: a missing capability is a
	// configuration state, not a runtime failure, so it warns once and stops.
	if ok, why := embed.EmbeddingCapability(cfg); !ok {
		log.Printf("  skip embeddings: %s\n", why)
		return nil
	}

	// Resolve the embedding mode from config + CLI overrides + provider
	// capability. This fails fast (before any content is fetched or any
	// /files request is made) when an unsupported mode is forced.
	mode, rationale, err := SelectMode(cfg.Config.Embedding.Mode, opts.Realtime, opts.Batch, p.provider.Capabilities)
	if err != nil {
		return err
	}
	log.Printf("embedding mode: %s (%s)\n", mode, rationale)
	sink := newEmbeddingSink(db, opts)

	// Claim the embedding profile before any chunk embedding is written. This
	// is the pass's transaction boundary: a fingerprint mismatch on a full
	// index fails fast here, before any content is fetched or any embedding is
	// persisted, so old vectors can never be silently mixed with a new vector
	// space. On an empty index a config change may establish a new profile.
	if err := db.ClaimEmbeddingProfile(ctx, store.ProfileFromConfig(cfg)); err != nil {
		return err
	}

	if mode == ModeBatch {
		// The async provider batch is text-only: multimodal models are
		// rejected up front. The pending set is streamed in keyset pages
		// and uploaded as bounded segments (streamBatchPendingChunks), so
		// a fresh index over a large corpus no longer materializes every
		// pending chunk — and every provider-side copy of it — in memory.
		if cfg.Config.Embedding.IsMultimodal() {
			return fmt.Errorf("async provider batch is text-only; multimodal models use the realtime request batch (remove --batch or set embedding.mode: realtime)")
		}
		total, images, err := p.db.CountChunksWithoutEmbeddingContext(ctx, opts.CollectionID, store.CollectionType(opts.Type), opts.Force)
		if err != nil {
			return fmt.Errorf("count pending chunks: %w", err)
		}
		if total == 0 {
			log.Printf("All chunks already have embeddings.")
			return nil
		}
		saved, streamErr := p.streamBatchPendingChunks(ctx, opts, log, total-images, images, sink)
		return p.finishEmbedPass(ctx, opts, log, sink, saved, streamErr)
	}

	// Realtime/VL passes stream the pending set in keyset pages of
	// batchPendingChunkPage chunks instead of materializing every pending chunk
	// with full content in one slice (~1 GB+ of chunk text at 1M pending
	// chunks). The COUNT mirrors the fetch predicate, so the upfront totals
	// stay exact.
	total, images, err := p.db.CountChunksWithoutEmbeddingContext(ctx, opts.CollectionID, store.CollectionType(opts.Type), opts.Force)
	if err != nil {
		return fmt.Errorf("count pending chunks: %w", err)
	}
	if total == 0 {
		log.Printf("All chunks already have embeddings.")
		return nil
	}
	log.Printf("Found %d chunks needing embeddings (%d text, %d image)", total, total-images, images)
	persisted, streamErr := p.streamPendingChunks(ctx, opts, log, total-images, images, sink)
	return p.finishEmbedPass(ctx, opts, log, sink, persisted, streamErr)
}

// finishEmbedPass publishes what a stopped pass saved. A deferred pass writes
// vectors to SQLite without touching the graph, and a later incremental sync
// never repairs IDs that are already in it, so it must publish even when the
// pass stops early — provider failure or interrupt alike: the batches saved
// before the stop would otherwise keep serving their old vectors. An eager
// pass already published every batch as it went. A provider failure announces
// its own publish; an interrupt is announced by publishSaved, which also
// covers the interrupt that lands later.
func (p *Pipeline) finishEmbedPass(ctx context.Context, opts Options, log Logger, sink embeddingSink, saved int, streamErr error) error {
	if streamErr != nil && !(sink.deferred && saved > 0) {
		return streamErr
	}
	if streamErr != nil && ctx.Err() == nil {
		log.Printf("\n  publishing the %d chunk(s) saved before the failure\n", saved)
	}
	publishErr := p.publishSaved(ctx, opts, log, sink, saved)
	if streamErr != nil && publishErr != nil {
		return errors.Join(streamErr, publishErr)
	}
	if publishErr != nil {
		return publishErr
	}
	return streamErr
}

// streamBatchPendingChunks runs the async provider batch over the pending
// set in bounded segments: keyset pages accumulate into a segment buffer,
// and each segment is uploaded, embedded, and persisted before the next
// begins. Peak memory is one segment plus one in-flight keyset page (plus
// the provider client's per-job copies), never the whole pending set — the
// previous full fetch held every
// chunk's decoded content in heap before the first upload. Multimodal
// models never reach here (rejected up front); image chunks are counted in
// the upfront WARN and skipped, exactly as the old full-fetch split did.
// textTotal/imageTotal come from the COUNT query that mirrors the fetch
// predicate. The returned count is how many chunks the pass saved, so the
// caller can still publish a deferred prefix when a later segment fails;
// unsaved chunks stay pending and retry on the next pass.
func (p *Pipeline) streamBatchPendingChunks(ctx context.Context, opts Options, log Logger, textTotal, imageTotal int, sink embeddingSink) (int, error) {
	log.Printf("Found %d chunks needing embeddings (%d text, %d image)", textTotal+imageTotal, textTotal, imageTotal)
	if p.provider.Document == nil {
		return 0, fmt.Errorf("text embedding client unavailable — check embedding.api_key")
	}
	if imageTotal > 0 {
		log.Printf("  WARN: %d image chunks skipped (model %q does not support multimodal)", imageTotal, p.cfg.Config.Embedding.Model)
		log.Printf("  To embed images, set model to a multimodal model (e.g. qwen3-vl-embedding) or set embedding.multimodal: true")
	}

	saved := 0
	var segment []store.Chunk
	segmentBytes := 0
	announced := false
	flush := func() error {
		if len(segment) == 0 {
			return nil
		}
		// Announce once per pass, but only when a batch client exists:
		// embedBatchContext would otherwise fail the pass right after a
		// banner claiming a batch job was submitted.
		if !announced && p.provider.Batch != nil {
			log.Printf("Using Batch API (async, 50%% cheaper)...\n")
			announced = true
		}
		updated, err := embedBatchContext(ctx, sink, p.provider.Batch, segment, chunkTexts(segment), log)
		if err != nil {
			return err
		}
		saved += updated
		segment = nil
		segmentBytes = 0
		return nil
	}

	for afterID := int64(0); ; {
		if err := ctx.Err(); err != nil {
			return saved, err
		}
		page, err := p.db.GetChunksWithoutEmbeddingPageContext(ctx, opts.CollectionID, store.CollectionType(opts.Type), afterID, p.pageSize, opts.Force)
		if err != nil {
			return saved, fmt.Errorf("fetch pending chunk page: %w", err)
		}
		if len(page) == 0 {
			break
		}
		for _, ch := range page {
			if ch.ChunkType == store.ChunkTypeImage {
				continue
			}
			segment = append(segment, ch)
			segmentBytes += len(ch.Content)
			if len(segment) >= p.batchSegmentSize || segmentBytes >= p.batchSegmentBytes {
				if err := flush(); err != nil {
					return saved, err
				}
			}
		}
		afterID = page[len(page)-1].ID
		if len(page) < p.pageSize {
			break
		}
	}
	if err := flush(); err != nil {
		return saved, err
	}
	if textTotal > 0 {
		log.Printf("Embedded %d/%d text chunks", saved, textTotal)
	}
	return saved, nil
}

// streamPendingChunks processes the realtime/VL pending set in keyset pages
// of p.pageSize chunks so a large backlog never materializes with
// full content in one slice. Each page saves through the pass's
// embeddingSink; the vector index is refreshed once at the end by the
// caller. textTotal/imageTotal come from the COUNT query that mirrors the
// fetch predicate, so progress lines stay exact without loading content. The
// returned count is how many chunks the pass saved, so the caller can still
// publish them when the pass stops early.
func (p *Pipeline) streamPendingChunks(ctx context.Context, opts Options, log Logger, textTotal, imageTotal int, sink embeddingSink) (int, error) {
	multimodal := p.cfg.Config.Embedding.IsMultimodal()
	if multimodal {
		if p.provider.VLQuery == nil {
			return 0, fmt.Errorf("multimodal embedding client unavailable — check embedding.vl_base_url")
		}
	} else if p.provider.Document == nil {
		return 0, fmt.Errorf("text embedding client unavailable — check embedding.api_key")
	}
	// Fail fast on a partially configured VL provider before any page is
	// embedded: checking only inside the loop could persist image pages and
	// then abort on a text page (or vice versa) when the other capability is
	// missing. The pass is resumable, but a fully up-front refusal is cheaper
	// to reason about and matches the pre-streaming behavior.
	if multimodal && textTotal > 0 && p.provider.VLText == nil {
		return 0, fmt.Errorf("multimodal text embedding capability unavailable")
	}
	if multimodal && imageTotal > 0 && p.provider.VLImage == nil {
		return 0, fmt.Errorf("multimodal image embedding capability unavailable")
	}
	if imageTotal > 0 && !multimodal {
		log.Printf("  WARN: %d image chunks skipped (model %q does not support multimodal)", imageTotal, p.cfg.Config.Embedding.Model)
		log.Printf("  To embed images, set model to a multimodal model (e.g. qwen3-vl-embedding) or set embedding.multimodal: true")
	}
	var textUpdated, imageUpdated int
	if multimodal {
		if textTotal > 0 {
			log.Printf("Embedding %d text chunks via VL realtime API...", textTotal)
		}
		if imageTotal > 0 {
			log.Printf("Embedding %d image chunks via VL realtime API...", imageTotal)
		}
	} else if textTotal > 0 {
		log.Printf("Using realtime API (synchronous)...\n")
	}

	for afterID := int64(0); ; {
		if err := ctx.Err(); err != nil {
			return textUpdated + imageUpdated, err
		}
		page, err := p.db.GetChunksWithoutEmbeddingPageContext(ctx, opts.CollectionID, store.CollectionType(opts.Type), afterID, p.pageSize, opts.Force)
		if err != nil {
			return textUpdated + imageUpdated, fmt.Errorf("fetch pending chunk page: %w", err)
		}
		if len(page) == 0 {
			break
		}
		var pageText, pageImage []store.Chunk
		for _, ch := range page {
			if ch.ChunkType == store.ChunkTypeImage {
				pageImage = append(pageImage, ch)
			} else {
				pageText = append(pageText, ch)
			}
		}
		if multimodal {
			if len(pageText) > 0 {
				if err := embedVLTextContext(ctx, sink, p.provider.VLText, pageText, log, &textUpdated, textTotal); err != nil {
					return textUpdated + imageUpdated, err
				}
			}
			if len(pageImage) > 0 {
				if err := embedVLImagesContext(ctx, sink, p.provider.VLImage, pageImage, log, &imageUpdated, imageTotal); err != nil {
					return textUpdated + imageUpdated, err
				}
			}
		} else if len(pageText) > 0 {
			if err := embedRealtimeContext(ctx, sink, p.provider.Document, pageText, chunkTexts(pageText), log, &textUpdated, textTotal); err != nil {
				return textUpdated + imageUpdated, err
			}
		}
		afterID = page[len(page)-1].ID
		if len(page) < p.pageSize {
			break
		}
	}
	// Terminate the last \r progress line; skipped when the pass printed no
	// progress at all (non-multimodal with only image chunks, all skipped).
	if multimodal || textTotal > 0 {
		log.Printf("\n")
	}
	if multimodal {
		log.Printf("Embedded %d/%d chunks via VL API", textUpdated+imageUpdated, textTotal+imageTotal)
	} else if textTotal > 0 {
		log.Printf("Embedded %d/%d text chunks", textUpdated, textTotal)
	}
	return textUpdated + imageUpdated, nil
}

func (p *Pipeline) syncVectorIndexIfNeeded(ctx context.Context, opts Options, log Logger) error {
	if !opts.VectorIndex {
		return nil
	}
	log.Printf("Syncing vector index...")
	var syncErr error
	if opts.Force {
		syncErr = p.db.SyncVectorIndexContext(ctx)
	} else {
		_, syncErr = p.db.SyncVectorIndexIncrementalContext(ctx)
	}
	if syncErr != nil {
		log.Printf("  WARN: vector index sync: %v", syncErr)
		return fmt.Errorf("vector index sync: %w", syncErr)
	}
	return nil
}

// embedVLTextContext runs the VL realtime text batches over one pending
// page. updated is the pass-cumulative counter so progress lines stay
// continuous across pages; the pass-level logs live in streamPendingChunks.
func embedVLTextContext(ctx context.Context, sink embeddingSink, vlClient embed.VLTextBatcher, textChunks []store.Chunk, log Logger, updated *int, total int) error {
	_, err := vlClient.EmbedTextsInBatchesContext(ctx, chunkTexts(textChunks), config.DefaultVLMaxContents, 200*time.Millisecond, func(batchStart int, embeddings [][]float32) error {
		return updateTextEmbeddings(ctx, sink, textChunks, batchStart, embeddings, updated, log, total)
	})
	if err != nil {
		return fmt.Errorf("text batch: %w", err)
	}
	return nil
}

// persistEmbeddingBatch is the single embeddings→persist path shared by all
// embedding loops in this file: it maps a batch of embeddings onto chunks
// (indexAt maps a batch position to a chunk index; out-of-range results and
// nil embeddings are skipped), honors ctx cancellation, and persists
// everything in one store batch, advancing *updated. Call sites own their
// progress logging and error wrapping.
func persistEmbeddingBatch(ctx context.Context, sink embeddingSink, chunks []store.Chunk, embeddings [][]float32, indexAt func(int) int, updated *int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var updates []store.ChunkEmbeddingUpdate
	for j, emb := range embeddings {
		if len(emb) == 0 {
			// Nothing to persist: neither record work for it nor send it to
			// the store, whose persist loop skips empty embeddings anyway.
			continue
		}
		idx := indexAt(j)
		if idx < 0 || idx >= len(chunks) {
			continue
		}
		updates = append(updates, store.ChunkEmbeddingUpdate{
			ChunkID:   chunks[idx].ID,
			Embedding: emb,
		})
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(updates) == 0 {
		return nil
	}
	if err := sink.save(ctx, updates); err != nil {
		return err
	}
	*updated += len(updates)
	return nil
}

func updateTextEmbeddings(ctx context.Context, sink embeddingSink, chunks []store.Chunk, batchStart int, embeddings [][]float32, updated *int, log Logger, total int) error {
	if err := persistEmbeddingBatch(ctx, sink, chunks, embeddings, func(j int) int { return batchStart + j }, updated); err != nil {
		return fmt.Errorf("batch update text embeddings: %w", err)
	}
	log.Printf("\r  text: %d/%d", *updated, total)
	return nil
}

// embedVLImagesContext runs the VL realtime image batches over one pending
// page. updated is the pass-cumulative counter so progress lines stay
// continuous across pages; the pass-level logs live in streamPendingChunks.
func embedVLImagesContext(ctx context.Context, sink embeddingSink, vlClient embed.VLImageBatcher, imageChunks []store.Chunk, log Logger, updated *int, total int) error {
	items := make([]embed.ImageBatchItem, len(imageChunks))
	for i, ch := range imageChunks {
		items[i] = embed.ImageBatchItem{ImagePath: ch.ImagePath, Text: ch.Content}
	}
	callback := func(batchStart int, embeddings [][]float32, validIndices []int) error {
		if err := persistEmbeddingBatch(ctx, sink, imageChunks, embeddings, func(j int) int {
			if j >= len(validIndices) {
				return -1
			}
			return validIndices[j]
		}, updated); err != nil {
			return fmt.Errorf("batch update image embeddings: %w", err)
		}
		log.Printf("\r  images: %d/%d", *updated, total)
		return nil
	}
	_, err := vlClient.EmbedImagesInBatchesContext(ctx, items, config.DefaultVLMaxImages, 500*time.Millisecond, callback)
	if err != nil {
		return fmt.Errorf("image batch: %w", err)
	}
	return nil
}

func embedBatchContext(ctx context.Context, sink embeddingSink, client embed.BatchEmbedder, chunks []store.Chunk, texts []string, log Logger) (int, error) {
	if client == nil {
		return 0, fmt.Errorf("batch embedding client is unavailable")
	}
	var embeddings [][]float32
	progress := func(status string, elapsed time.Duration) {
		log.Printf("\r  [%s] %s", elapsed.Round(time.Second), status)
	}
	embeddings, err := client.BatchEmbedAsyncContext(ctx, texts, progress, log)
	log.Printf("\n")
	if err != nil {
		return 0, fmt.Errorf("batch embed: %w", err)
	}
	updated := 0
	if err := persistEmbeddingBatch(ctx, sink, chunks, embeddings, func(j int) int { return j }, &updated); err != nil {
		return 0, fmt.Errorf("batch update embeddings: %w", err)
	}
	return updated, nil
}

// embedRealtimeContext runs the 25-chunk realtime batches over one pending
// page. updated is the pass-cumulative counter so progress lines stay
// continuous across pages; the pass-level logs live in streamPendingChunks.
func embedRealtimeContext(ctx context.Context, sink embeddingSink, client embed.DocumentEmbedder, chunks []store.Chunk, texts []string, log Logger, updated *int, total int) error {
	if client == nil {
		return fmt.Errorf("document embedding client is unavailable")
	}
	const batch = 25
	for i := 0; i < len(chunks); i += batch {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := i + batch
		if end > len(chunks) {
			end = len(chunks)
		}
		embeddings, err := client.EmbedDocumentsContext(ctx, texts[i:end])
		if err != nil {
			return fmt.Errorf("batch %d-%d: %w", i, end, err)
		}
		if err := persistEmbeddingBatch(ctx, sink, chunks, embeddings, func(j int) int { return i + j }, updated); err != nil {
			return fmt.Errorf("batch update embeddings: %w", err)
		}
		log.Printf("\r  %d/%d", *updated, total)
	}
	return nil
}

// stdoutLogger is the production Logger backed by a writer (io.Discard in
// hooks, os.Stdout in the CLI).
type stdoutLogger struct{ w io.Writer }

func (l stdoutLogger) Printf(format string, args ...any) {
	fmt.Fprintf(l.w, format, args...)
}

// NewStdoutLogger returns a Logger writing to w.
func NewStdoutLogger(w io.Writer) Logger { return stdoutLogger{w: w} }
