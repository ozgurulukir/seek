package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/ozgurulukir/seek/internal/config"
	"github.com/ozgurulukir/seek/internal/indexer"
	"github.com/ozgurulukir/seek/internal/pipeline"
	"github.com/ozgurulukir/seek/internal/store"
)

// requireDeps is the canonical nil-dependency guard for CollectionService:
// every exported method checks exactly the dependencies it uses, and one
// uniform error names what is missing instead of per-method guard drift.
// Supported names: "store", "pipeline", "indexer"; the check-and-format
// logic is shared via depView/notConfigured (see deps.go).
func (s *CollectionService) requireDeps(names ...string) error {
	if s == nil {
		return notConfigured("collection service", nil)
	}
	missing := depView{store: s.store, cfg: s.cfg, pipeline: s.pipeline, indexer: s.indexer}.missing(names)
	if len(missing) > 0 {
		return notConfigured("collection service", missing)
	}
	return nil
}

// collectionByName resolves a collection so a store failure keeps its cause;
// only a genuine miss reports "not found" (review 2026-09-17 L16 follow-up).
func (s *CollectionService) collectionByName(name string) (*store.Collection, error) {
	col, err := s.store.GetCollectionByName(name)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("collection %q not found", name)
		}
		return nil, fmt.Errorf("load collection %q: %w", name, err)
	}
	return col, nil
}

// CollectionService is the collection lifecycle boundary between commands and
// persistence. Commands call this service instead of orchestrating SQL/Store
// details directly, so the CLI and MCP surfaces share one request path.
//
// Rename, Reindex, and Backfill never touch source files; they only manage
// the index lifecycle described by the plan (source files remain the source
// of truth).
type CollectionService struct {
	store    *store.Store
	pipeline *pipeline.Pipeline
	cfg      *config.AppConfig
	indexer  *indexer.Indexer
}

// NewCollectionService builds the lifecycle service from a composed Runtime.
func NewCollectionService(r *Runtime) *CollectionService {
	if r == nil {
		return nil
	}
	return &CollectionService{
		store:    r.Store,
		pipeline: r.Pipeline,
		cfg:      r.cfgValue,
		indexer:  r.Indexer,
	}
}

// NewCollectionServiceFromStore builds the lifecycle service for the
// READ-ONLY surface (List/Show) from a Store alone, matching the lightweight
// composition path `seek collection list/show` uses. They only need
// CollectionDetails, so they must not open the full runtime (embedding
// provider, vector index) — that would inherit its latency, warnings, and
// failure modes (review M3). Rename/Reindex/Backfill still require the full
// Runtime via NewCollectionService.
func NewCollectionServiceFromStore(s *store.Store) *CollectionService {
	if s == nil {
		return nil
	}
	return &CollectionService{store: s}
}

// CollectionInfo is the presentation contract for collection list/show.
// JSON tags keep `seek collection list --json` / `show --json` aligned with
// the snake_case wire convention used by `seek search --json` and
// `seek fields --json`.
type CollectionInfo struct {
	Name            string               `json:"name"`
	Type            store.CollectionType `json:"type"`
	Path            string               `json:"path"`
	Pattern         string               `json:"pattern,omitempty"`
	ParserName      string               `json:"parser_name,omitempty"`
	ParserVersion   int                  `json:"parser_version,omitempty"`
	Backend         string               `json:"backend,omitempty"`
	Documents       int                  `json:"documents"`
	Chunks          int                  `json:"chunks"`
	EmbeddedChunks  int                  `json:"embedded_chunks"`
	SemanticCurrent int                  `json:"semantic_current"`
	SemanticStale   int                  `json:"semantic_stale"`
	SemanticError   int                  `json:"semantic_error"`
	// SemanticNone is Documents minus the recorded current/stale/error states.
	SemanticNone int `json:"semantic_none"`
	// LastSyncErrors carries the most recent per-file sync failures. Sync
	// failures are not yet persisted to the store, so this stays empty until a
	// sync-error log lands; it is part of the surface now so show output does
	// not need a schema change later.
	LastSyncErrors []string `json:"last_sync_errors,omitempty"`
}

// List returns every collection with its detail accounting in one store query.
func (s *CollectionService) List(ctx context.Context) ([]CollectionInfo, error) {
	if err := s.requireDeps("store"); err != nil {
		return nil, err
	}
	details, err := s.store.CollectionDetails(ctx)
	if err != nil {
		return nil, fmt.Errorf("list collections: %w", err)
	}
	out := make([]CollectionInfo, 0, len(details))
	for _, d := range details {
		out = append(out, toCollectionInfo(d))
	}
	return out, nil
}

// Show returns the detail accounting for one collection by name.
func (s *CollectionService) Show(ctx context.Context, name string) (CollectionInfo, error) {
	if err := s.requireDeps("store"); err != nil {
		return CollectionInfo{}, err
	}
	details, err := s.store.CollectionDetails(ctx)
	if err != nil {
		return CollectionInfo{}, fmt.Errorf("show collection: %w", err)
	}
	for _, d := range details {
		if d.Name == name {
			return toCollectionInfo(d), nil
		}
	}
	return CollectionInfo{}, fmt.Errorf("collection %q not found", name)
}

// Rename atomically renames a collection. Only the index label changes; the
// source path and every document/chunk/FTS/fast-field/embedding stay intact.
func (s *CollectionService) Rename(ctx context.Context, oldName, newName string) error {
	if err := s.requireDeps("store"); err != nil {
		return err
	}
	if strings.TrimSpace(newName) == "" {
		return fmt.Errorf("rename collection: new name must not be empty")
	}
	return s.store.RenameCollection(ctx, oldName, newName)
}

// ReindexOptions controls a full collection reindex.
type ReindexOptions struct {
	// AllowVectorSpaceChange permits clearing the embedding profile and
	// re-embedding the collection's chunks when the stored profile mismatches
	// the current config. Without it, a mismatch refuses with a reindex hint
	// so the vector space is never changed silently. The clear is collection-
	// scoped safe only when no OTHER collection holds embedded chunks (the
	// profile is store-global); otherwise the reindex refuses even with
	// AllowVectorSpaceChange set.
	AllowVectorSpaceChange bool
}

// ReindexResult is the outcome of one reindex pass.
type ReindexResult struct {
	// Report is the underlying collection sync outcome.
	Report indexer.SyncReport
	// VectorSpaceChanged reports whether the embedding profile was cleared
	// because the stored vector space did not match the current config.
	VectorSpaceChanged bool
}

// Reindex re-reads the source files and rebuilds the FTS/chunks/fast-fields
// lifecycle, then re-embeds the collection's chunks. It follows the embedding
// profile contract: before any re-embedding the stored profile is validated
// against the current config. A mismatch refuses the pass (unless
// AllowVectorSpaceChange opts into the clear/reclaim contract) instead of
// silently mixing two vector spaces, and refuses outright when other
// collections still hold embedded chunks — the profile is store-global, so a
// collection-scoped reindex keeps its guard (checkOthers). A config without an
// embedding model skips profile validation — there is nothing to embed, so a
// keyword-only reindex is never blocked.
//
// For a store-wide recovery (e.g. after an embedding model/dimension change
// across every collection) use ReindexAll, which re-syncs and re-embeds all
// collections so the store-global profile can be cleared safely.
func (s *CollectionService) Reindex(ctx context.Context, name string, opts ReindexOptions, log pipeline.Logger) (ReindexResult, error) {
	if err := s.requireDeps("store", "pipeline"); err != nil {
		return ReindexResult{}, err
	}
	col, err := s.collectionByName(name)
	if err != nil {
		return ReindexResult{}, err
	}
	results, err := s.reindexCollections(ctx, []store.Collection{*col}, opts, true, log)
	if err != nil {
		if len(results) == 1 {
			return results[0], err
		}
		return ReindexResult{}, err
	}
	return results[0], nil
}

// ReindexAll is the store-wide recovery pass: it re-syncs every collection
// sequentially and re-embeds them all. Because every collection is re-embedded
// in the new vector space, the store-global embedding profile can be cleared
// safely — no collection is left orphaned on the old space. This is the safe,
// store-wide form of the old "seek rm && seek add && seek embed -f" recovery,
// and it never touches source files. Changing the vector space for the whole
// store is a deliberate action, so it requires AllowVectorSpaceChange.
func (s *CollectionService) ReindexAll(ctx context.Context, opts ReindexOptions, log pipeline.Logger) ([]ReindexResult, error) {
	if err := s.requireDeps("store", "pipeline"); err != nil {
		return nil, err
	}
	if !opts.AllowVectorSpaceChange {
		return nil, fmt.Errorf(
			"reindex --all requires --allow-vector-space-change: the embedding profile is store-global, so reindexing every collection changes the vector space for all collections")
	}
	cols, err := s.store.ListCollections()
	if err != nil {
		return nil, fmt.Errorf("list collections: %w", err)
	}
	return s.reindexCollections(ctx, cols, opts, false, log)
}

// reindexCollections is the shared reindex protocol behind Reindex and
// ReindexAll: it validates the embedding profile, backs up the embedding space
// when a reset is needed, clears the profile on mismatch per collection
// (checkOthers=true for the collection-scoped path so it refuses while other
// collections still hold embedded chunks), force-syncs, and verifies the
// embedding rebuild completed — restoring the backup on every failure path
// (restoreEmbeddingSpace is a no-op with a nil backup). The two wrappers
// differ only in the collection list and the checkOthers guard; this keeps the
// destructive vector-space swap in exactly one place.
func (s *CollectionService) reindexCollections(ctx context.Context, cols []store.Collection, opts ReindexOptions, checkOthers bool, log pipeline.Logger) ([]ReindexResult, error) {
	results := make([]ReindexResult, 0, len(cols))
	var backup *store.EmbeddingSpaceBackup
	resetApplied := false
	embedEnabled := s.cfg != nil && s.cfg.Config.Embedding.Model != ""

	if embedEnabled && opts.AllowVectorSpaceChange {
		needsReset, err := s.embeddingResetNeeded(ctx)
		if err != nil {
			return nil, err
		}
		if needsReset {
			backup, err = s.store.BackupEmbeddingSpace(ctx)
			if err != nil {
				return nil, fmt.Errorf("backup embedding space: %w", err)
			}
		}
	}

	for i := range cols {
		col := &cols[i]
		// A config without an embedding model skips profile validation — there
		// is nothing to embed, so a keyword-only reindex is never blocked.
		changed := false
		if embedEnabled {
			c, err := s.clearProfileOnMismatch(ctx, col.ID, col.Name, opts.AllowVectorSpaceChange, checkOthers)
			if err != nil {
				if resetApplied {
					err = s.restoreEmbeddingSpace(ctx, backup, err)
				}
				return results, err
			}
			changed = c
			resetApplied = resetApplied || changed
		}

		report, err := s.pipeline.Sync(ctx, col, pipeline.Options{
			Force:       true,
			VectorIndex: true,
		}, log)
		if err != nil {
			// Surface the failed sync's report too (the old collection-scoped
			// Reindex carried it back to the caller on failure).
			results = append(results, ReindexResult{Report: report, VectorSpaceChanged: changed})
			return results, s.restoreEmbeddingSpace(ctx, backup, err)
		}
		results = append(results, ReindexResult{Report: report, VectorSpaceChanged: changed})
	}

	if resetApplied {
		// The verification only needs the pending-set size, so count instead
		// of fetching full chunks: after a store-wide reset the pending set
		// can be the entire corpus, and decoding all of its content just to
		// classify images is wasted memory and time.
		scope := int64(0)
		if checkOthers {
			scope = cols[0].ID
		}
		total, images, countErr := s.store.CountChunksWithoutEmbeddingContext(ctx, scope, "", false)
		required := s.requiredPendingEmbeddings(total, images)
		if countErr != nil || required > 0 {
			if countErr == nil {
				countErr = fmt.Errorf("%d supported chunks remain without embeddings", required)
			}
			rebuildErr := fmt.Errorf("embedding rebuild incomplete: %w", countErr)
			return results, s.restoreEmbeddingSpace(ctx, backup, rebuildErr)
		}
	}
	return results, nil
}

func (s *CollectionService) restoreEmbeddingSpace(ctx context.Context, backup *store.EmbeddingSpaceBackup, err error) error {
	if restoreErr := s.store.RestoreEmbeddingSpace(ctx, backup); restoreErr != nil {
		return fmt.Errorf("%w; restore embedding space: %w", err, restoreErr)
	}
	return err
}

// requiredPendingEmbeddings reports how many pending chunks the current
// embedding model is expected to embed: every chunk for a multimodal model,
// everything except image chunks otherwise. (total, images) comes straight
// from CountChunksWithoutEmbeddingContext.
func (s *CollectionService) requiredPendingEmbeddings(total, images int) int {
	if s.cfg != nil && s.cfg.Config.Embedding.IsMultimodal() {
		return total
	}
	return total - images
}

func (s *CollectionService) embeddingResetNeeded(ctx context.Context) (bool, error) {
	status, err := s.store.EvaluateVectorSpace(ctx, store.ProfileFromConfig(s.cfg), 0)
	if err != nil {
		return false, fmt.Errorf("validate embedding profile: %w", err)
	}
	// A reset is only needed when the mismatch has embeddings to clear; an
	// empty index lets the pipeline claim the new space on the first write.
	return status.RequiresReset(), nil
}

// clearProfileOnMismatch validates the stored embedding profile against the
// current config through the store's shared vector-space gate and, on a
// mismatch over a non-empty index, clears the profile (opting into the new
// vector space) so the force re-embed below establishes it. It returns
// whether the profile was cleared.
//
// The embedding profile is store-global, so clearing it invalidates every
// collection's embeddings. When checkOthers is true (the collection-scoped
// path) it refuses if any OTHER collection still holds chunks in the stored
// space (VectorSpaceMismatchStore) — clearing would orphan them and the
// forced vector-index rebuild would then hit a dimension mismatch. When
// checkOthers is false (the --all path) every collection is re-embedded, so
// nothing is orphaned and the collection distinction is not even resolved.
func (s *CollectionService) clearProfileOnMismatch(ctx context.Context, colID int64, name string, allowChange, checkOthers bool) (bool, error) {
	// The store-wide --all path never needs the collection distinction: both
	// mismatch kinds end in the same reset, so it is evaluated store-wide.
	scope := int64(0)
	if checkOthers {
		scope = colID
	}
	status, err := s.store.EvaluateVectorSpace(ctx, store.ProfileFromConfig(s.cfg), scope)
	if err != nil {
		return false, fmt.Errorf("validate embedding profile: %w", err)
	}
	if !status.RequiresReset() {
		// An empty index carries nothing to invalidate: the pipeline's
		// ClaimEmbeddingProfile establishes the new vector space on the first
		// embedding write, matching the prior plan's contract.
		return false, nil
	}
	if checkOthers && status.Kind == store.VectorSpaceMismatchStore {
		return false, fmt.Errorf(
			"%w: collection %q reindex would clear the store-wide embedding profile, but other collections still hold chunks embedded in a different vector space; use a store-wide reset: %s",
			store.ErrProfileMismatch, name, store.ReindexVectorSpaceCommand)
	}
	if !allowChange {
		return false, fmt.Errorf(
			"%w: stored embeddings were built with a different vector space; re-run with --allow-vector-space-change to clear and re-embed this collection, or reindex with: %s",
			store.ErrProfileMismatch, store.ReindexVectorSpaceCommand)
	}
	// Clear every old embedding before the force re-embed below establishes the
	// new vector space. The profile is store-global, so retaining embeddings in
	// other collections would allow old and new vector spaces to be mixed if a
	// later collection failed.
	if err := s.store.ResetEmbeddingSpaceForProfile(ctx, status.Desired); err != nil {
		return false, fmt.Errorf("reset embedding space: %w", err)
	}
	return true, nil
}

// SyncPath validates that path is canonically inside the collection's
// registered path — rejecting outside paths, symlink/junction escapes, and
// Windows case-normalization escapes (plan §3.3) — and then runs the
// whole-collection sync through the collection's type-aware handler via the
// pipeline → indexer registry.
//
// The path is a security guard, NOT a scope filter: it does not restrict
// which files are indexed, so the returned report carries collection-wide
// counts. True per-path indexing (plumbing the path through the pipeline and
// every handler with per-path orphan/embedding semantics) is out of scope for
// this plan.
func (s *CollectionService) SyncPath(ctx context.Context, name, path string, opts pipeline.Options, log pipeline.Logger) (indexer.SyncReport, error) {
	if err := s.requireDeps("store", "pipeline"); err != nil {
		return indexer.SyncReport{}, err
	}
	col, err := s.collectionByName(name)
	if err != nil {
		return indexer.SyncReport{}, err
	}
	if err := ValidateCollectionPath(col, path); err != nil {
		return indexer.SyncReport{}, err
	}
	return s.pipeline.Sync(ctx, col, opts, log)
}

// Backfill runs a collection-scoped semantic fast-field backfill without
// touching source files, embeddings, the FTS index, or the vector index. It
// re-enriches every document whose semantic fingerprint is stale or absent
// from the already-indexed chunks and atomically updates the fast fields plus
// fingerprint/status (see indexer.BackfillSemantic). The CLI caller holds the
// writer lock (same model as sync/embed); cancellation via ctx stops the pass
// at the next document boundary.
func (s *CollectionService) Backfill(ctx context.Context, name string, log pipeline.Logger) (indexer.BackfillReport, error) {
	if err := s.requireDeps("store", "indexer"); err != nil {
		return indexer.BackfillReport{}, err
	}
	// Route indexer diagnostics to the caller's logger (stderr from cmd)
	// instead of the Indexer's stdout default (review 2026-09-17 L15).
	s.indexer.WithLogger(log)
	col, err := s.collectionByName(name)
	if err != nil {
		return indexer.BackfillReport{}, err
	}
	return s.indexer.BackfillSemantic(ctx, col, log)
}

// toCollectionInfo maps the persisted detail row to the presentation contract.
func toCollectionInfo(d store.CollectionDetail) CollectionInfo {
	return CollectionInfo{
		Name:            d.Name,
		Type:            d.Type,
		Path:            d.Path,
		Pattern:         d.Pattern,
		ParserName:      d.ParserName,
		ParserVersion:   d.ParserVersion,
		Backend:         d.Backend,
		Documents:       d.Documents,
		Chunks:          d.Chunks,
		EmbeddedChunks:  d.EmbeddedChunks,
		SemanticCurrent: d.SemanticCurrent,
		SemanticStale:   d.SemanticStale,
		SemanticError:   d.SemanticError,
		SemanticNone:    d.Documents - d.SemanticCurrent - d.SemanticStale - d.SemanticError,
	}
}
