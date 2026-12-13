package store

import (
	"container/heap"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"math"

	"github.com/viterin/vek/vek32"
)

// Vector semantic search and the HNSW index sync lifecycle. Extracted from
// store.go as part of the god-object decomposition — a mechanical move,
// no changes.

func (s *Store) SyncVectorIndexContext(ctx context.Context) error {
	_, err := s.syncVectorIndexFullContext(ctx)
	return err
}

// pendingEmbedding is a scanned row whose BLOB is decoded after its cursor is
// closed, so vector work does not run against an open SQLite read cursor.
type pendingEmbedding struct {
	id  int64
	emb []byte
}

// feedGenerationHash feeds one (id, embedding) row into the generation hash.
// It is the single definition of the generation byte stream — the id as a
// little-endian uint64 followed by the raw blob, empty blobs included — so
// the stamp a full sync captures while draining and the standalone
// recomputation in vectorGenerationContext can never drift apart.
//
// Changing this byte stream changes every generation stamp: bump the HNSW
// vector manifest version (vector_index.go, hnswIndex.Save/Load — currently
// the literal 3, there is no constant) in the same change, so graphs
// persisted under the old stream are rejected at load and rebuilt
// deliberately (the v2→v3 precedent) instead of being reconciled against
// a generation they were never built under.
func feedGenerationHash(h hash.Hash, chunkID int64, blob []byte) {
	var idBuf [8]byte
	binary.LittleEndian.PutUint64(idBuf[:], uint64(chunkID))
	_, _ = h.Write(idBuf[:])
	_, _ = h.Write(blob)
}

// drainPendingEmbeddings drains one batch of (id, embedding) rows into
// pendingEmbedding items, skipping empty blobs, and closes the cursor before
// any decode/Add work runs against it. scanned counts every row seen (empty
// blobs included) so keyset pagination callers can detect the last batch, and
// lastScannedID reports the highest row id seen so pagination advances even
// through all-empty batches. errPrefix names the caller in row-iteration errors.
//
// When h is non-nil it is fed every scanned row in scan order via
// feedGenerationHash — the exact input vectorGenerationContext hashes — so a
// full sync can capture the generation of the state it is building from
// without a second scan. Callers that only load missing rows pass nil.
func drainPendingEmbeddings(rows *sql.Rows, errPrefix string, h hash.Hash) (items []pendingEmbedding, scanned int, lastScannedID int64, err error) {
	items = make([]pendingEmbedding, 0)
	for rows.Next() {
		var chunkID int64
		var embBlob []byte
		if err := rows.Scan(&chunkID, &embBlob); err != nil {
			rows.Close()
			return nil, scanned, lastScannedID, fmt.Errorf("%s: %w", errPrefix, err)
		}
		scanned++
		lastScannedID = chunkID
		if h != nil {
			feedGenerationHash(h, chunkID, embBlob)
		}
		if len(embBlob) == 0 {
			continue
		}
		items = append(items, pendingEmbedding{id: chunkID, emb: embBlob})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, scanned, lastScannedID, fmt.Errorf("%s: %w", errPrefix, err)
	}
	rows.Close()
	return items, scanned, lastScannedID, nil
}

// addPendingEmbeddings decodes and inserts pending items into idx under the
// given context, returning how many were added. It is the single ctx-checked
// decode→Add loop shared by the full and incremental vector syncs.
func addPendingEmbeddings(ctx context.Context, idx VectorIndex, items []pendingEmbedding) (int, error) {
	added := 0
	for i := range items {
		if err := ctx.Err(); err != nil {
			return added, err
		}
		if err := idx.Add(items[i].id, decodeEmbedding(items[i].emb)); err != nil {
			return added, err
		}
		added++
	}
	return added, nil
}

func (s *Store) syncVectorIndexFullContext(ctx context.Context) (int, error) {
	current := s.vector()
	if current == nil {
		return 0, nil
	}

	// Build known backends off to the side. Publishing only after a complete
	// rebuild preserves the previous graph when SQLite contains a malformed or
	// dimension-mismatched vector, or when the context is cancelled. Custom
	// backends retain the legacy clear-and-rebuild behavior because the public
	// interface does not expose enough configuration to clone them safely.
	target, replace, err := emptyVectorIndexLike(current)
	if err != nil {
		return 0, fmt.Errorf("prepare vector index rebuild: %w", err)
	}
	if !replace {
		target = current
		if err := target.Clear(); err != nil {
			return 0, fmt.Errorf("clear vector index: %w", err)
		}
	}

	// Read and decode in bounded batches so the BLOB cursor is closed before
	// CPU-heavy decoding and graph insertion, without holding the whole
	// embedding table in memory.
	const fullSyncBatch = 500
	added := 0
	// Capture the generation of the state being scanned, in the same pass
	// that builds the candidate: the published graph and its generation
	// then always describe the same DB snapshot.
	generationHash := sha256.New()
	lastID := int64(math.MinInt64)
	for {
		if err := ctx.Err(); err != nil {
			return added, err
		}
		rows, err := s.db.QueryContext(ctx,
			`SELECT id, embedding FROM chunks WHERE embedding IS NOT NULL AND id > ? ORDER BY id LIMIT ?`,
			lastID, fullSyncBatch)
		if err != nil {
			return added, err
		}

		items, scanned, batchLastID, err := drainPendingEmbeddings(rows, "sync vector index rows", generationHash)
		if err != nil {
			return added, err
		}
		// Advance the keyset cursor even through batches with empty blobs so
		// pagination can never stall on a run of all-empty rows.
		if scanned > 0 {
			lastID = batchLastID
		}

		batchAdded, err := addPendingEmbeddings(ctx, target, items)
		added += batchAdded
		if err != nil {
			return added, err
		}
		if scanned < fullSyncBatch {
			break
		}
	}
	generation := hex.EncodeToString(generationHash.Sum(nil))
	if replace {
		if candidate, ok := target.(*hnswIndex); ok {
			candidate.SetManifestGeneration(generation)
		}
		if err := publishVectorIndexRebuild(current, target); err != nil {
			return added, fmt.Errorf("publish vector index rebuild: %w", err)
		}
	} else if metadata, ok := target.(VectorIndexMetadata); ok {
		metadata.SetManifestGeneration(generation)
	}
	// The graph now matches the scanned DB state, replaced vectors
	// included: any pending value drift is healed.
	s.vectorValuesStale = false
	return added, nil
}

// vectorRowQuerier is satisfied by both *sql.DB and *sql.Tx.
type vectorRowQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// purgeVectorEntries removes the vector-graph entries of every embedded chunk
// matched by query, streaming the ID scan so a large purge never materializes
// an ID list. It is called INSIDE the deleting transaction, before the chunk
// rows are removed: if the transaction later rolls back, the rows survive and
// the next incremental sync simply re-adds the deleted IDs (self-healing).
// Backends without a safe per-id Delete (HNSW — coder/hnsw v0.6.1 Delete leaks
// deleted nodes into Search results and panics nondeterministically, see
// hnswIndex.Delete) are skipped and left to the Len()>dbCount full-rebuild
// heuristic in SyncVectorIndexIncrementalContext (audit T6, 2026-11-21).
func (s *Store) purgeVectorEntries(ctx context.Context, q vectorRowQuerier, query string, args ...any) error {
	idx := s.vector()
	if idx == nil {
		return nil
	}
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("scan vector entries to purge: %w", err)
	}
	defer rows.Close()
	found := false
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		var id int64
		if err := rows.Scan(&id); err != nil {
			return fmt.Errorf("scan vector purge id: %w", err)
		}
		found = true
		if !idx.Contains(id) {
			continue
		}
		if err := idx.Delete(id); err != nil {
			if errors.Is(err, ErrVectorDeleteUnsupported) {
				// Backend (HNSW) purges stale entries via the full-rebuild
				// heuristic instead; leave this entry to it.
				continue
			}
			return fmt.Errorf("delete vector entry %d: %w", id, err)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate vector purge ids: %w", err)
	}
	if found {
		// Embedded rows are about to leave the DB; until a sync reconciles
		// the graph, its generation no longer describes DB state. Safe
		// direction: a rolled-back transaction only costs a rebuild.
		s.invalidateVectorGeneration()
	}
	return nil
}

// invalidateVectorGeneration marks the live graph's generation unproven.
// Every DB mutation the graph has not been reconciled with must call this;
// recovery rebuilds from an unproven ("") generation instead of trusting it.
func (s *Store) invalidateVectorGeneration() {
	s.vectorGenEpoch++
	if metadata, ok := s.vector().(VectorIndexMetadata); ok {
		metadata.SetManifestGeneration("")
	}
}

// establishVectorGeneration stamps the current DB generation as the graph's
// provenance. Callers must only invoke it after a sync that reconciled the
// graph with the DB (full rebuild, or incremental with every DB id present
// and no surplus entries). Two guards keep the stamp honest: a replaced
// in-graph vector (vectorValuesStale) is invisible to the ID-only scan, and
// any invalidation during the hash scan (epoch moved) means the stamp may
// describe a DB state the scanned graph never matched — in both cases the
// graph stays unproven for a full sync or recovery to rebuild.
func (s *Store) establishVectorGeneration(ctx context.Context, epoch uint64) error {
	if s.vectorValuesStale {
		return nil
	}
	metadata, ok := s.vector().(VectorIndexMetadata)
	if !ok {
		return nil
	}
	generation, err := s.vectorGenerationContext(ctx)
	if err != nil {
		return fmt.Errorf("calculate vector generation: %w", err)
	}
	if s.vectorGenEpoch != epoch {
		return nil
	}
	metadata.SetManifestGeneration(generation)
	return nil
}

// SyncVectorIndexIncremental adds newly embedded chunks that are not yet in the vector index.
// If the vector index is empty or contains stale entries from deleted documents, it runs a full sync.
// It scans only chunk IDs first to avoid loading megabytes of embedding BLOBs into memory.
func (s *Store) SyncVectorIndexIncremental() (int, error) {
	return s.SyncVectorIndexIncrementalContext(context.Background())
}

func (s *Store) SyncVectorIndexIncrementalContext(ctx context.Context) (int, error) {
	if s.vector() == nil {
		return 0, nil
	}
	// Provenance may only be re-established against the DB state scanned
	// below; any invalidation after this point aborts the stamp.
	epoch := s.vectorGenEpoch

	if s.vector().Len() == 0 {
		return s.syncVectorIndexFullContext(ctx)
	}

	var dbCount int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM chunks WHERE embedding IS NOT NULL`).Scan(&dbCount); err != nil {
		return 0, err
	}

	// Safety net (restore paths, crash windows between a SQLite delete and its
	// graph purge): if the index has more entries than the DB has embedded
	// chunks, chunks were deleted; perform a full sync to purge stale entries.
	if s.vector().Len() > dbCount {
		return s.syncVectorIndexFullContext(ctx)
	}

	// Fast ID-only scan: minimal RAM & I/O (does not read multi-megabyte BLOBs)
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM chunks WHERE embedding IS NOT NULL`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	var missingIDs []int64
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		var chunkID int64
		if err := rows.Scan(&chunkID); err != nil {
			return 0, err
		}
		if !s.vector().Contains(chunkID) {
			missingIDs = append(missingIDs, chunkID)
		}
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("sync vector index id scan: %w", err)
	}

	if len(missingIDs) == 0 {
		// Nothing to add. If provenance was invalidated since the graph was
		// built, re-establish it — but only when the graph provably covers
		// the DB set (Len == dbCount with every DB id contained, per the
		// scan above) and no in-graph vector was replaced underneath it
		// (vectorValuesStale: ID equality cannot prove value equality).
		// Surplus entries fall through to the Len>dbCount heuristic on a
		// later pass; replaced vectors are healed by the full syncs that
		// own replacements (force passes and
		// PublishChunkEmbeddingsBatchContext), never by this ID-only scan.
		if generationReestablishable(s.vector(), dbCount, s.vectorValuesStale) {
			if err := s.establishVectorGeneration(ctx, epoch); err != nil {
				return 0, err
			}
		}
		return 0, nil
	}

	// Load and insert embeddings only for missing chunks in batches of up to 500 items
	const batchSize = 500
	added := 0

	for i := 0; i < len(missingIDs); i += batchSize {
		if err := ctx.Err(); err != nil {
			return added, err
		}

		end := i + batchSize
		if end > len(missingIDs) {
			end = len(missingIDs)
		}
		batchIDs := missingIDs[i:end]

		args := make([]interface{}, len(batchIDs))
		for j, id := range batchIDs {
			args[j] = id
		}

		query := "SELECT id, embedding FROM chunks WHERE id IN (" + sqlPlaceholders(len(batchIDs)) + ")"
		rows, err := s.db.QueryContext(ctx, query, args...)
		if err != nil {
			return added, fmt.Errorf("load embeddings batch: %w", err)
		}

		items, _, _, err := drainPendingEmbeddings(rows, "load embeddings batch rows", nil)
		if err != nil {
			return added, err
		}

		batchAdded, err := addPendingEmbeddings(ctx, s.vector(), items)
		added += batchAdded
		if err != nil {
			return added, err
		}
	}

	// Every missing id is now in the graph. Re-establish provenance only
	// when the graph size matches the DB embedded set exactly (no ghost
	// surplus) and no in-graph vector was replaced underneath it;
	// otherwise leave it unproven for a full sync or recovery to rebuild.
	if generationReestablishable(s.vector(), dbCount, s.vectorValuesStale) {
		if err := s.establishVectorGeneration(ctx, epoch); err != nil {
			return added, err
		}
	}

	return added, nil
}

// generationReestablishable is the single home of the re-establish guard: an
// unstamped graph may be stamped from an incremental pass only when the
// backend exposes manifest metadata, its size provably covers the DB
// embedded set, and no in-graph vector was replaced underneath it (ID
// equality cannot prove value equality).
func generationReestablishable(idx VectorIndex, dbCount int, valuesStale bool) bool {
	metadata, ok := idx.(VectorIndexMetadata)
	return ok && metadata.ManifestGeneration() == "" && idx.Len() == dbCount && !valuesStale
}

// emptyVectorGeneration is the vectorGeneration of a DB with no embedded
// chunks: sha256 of no input. It differs from "" (unproven provenance), so
// an empty-but-proven graph does not rebuild on every open.
var emptyVectorGeneration = hex.EncodeToString(sha256.New().Sum(nil))

func (s *Store) vectorGenerationContext(ctx context.Context) (string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, embedding FROM chunks WHERE embedding IS NOT NULL ORDER BY id`)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	h := sha256.New()
	for rows.Next() {
		var id int64
		var embedding []byte
		if err := rows.Scan(&id, &embedding); err != nil {
			return "", err
		}
		feedGenerationHash(h, id, embedding)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// SearchVectorContext performs vector search while honoring cancellation for
// both the HNSW result fetch and the linear-scan fallback.
func (s *Store) SearchVectorContext(ctx context.Context, queryEmb []float32, limit int, filters *FilterSet) ([]SearchResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Fail fast when the persisted embeddings were produced by a different
	// vector space than the current config. This is the primary guard against
	// querying old vectors after a model/dimensions/task-prefix change.
	if err := s.validateVectorProfile(ctx); err != nil {
		return nil, err
	}
	// Use HNSW index if available
	if s.vector() != nil {
		// HNSW returns chunk IDs; we push filters into the SQL fetch query
		// so the DB handles filtering efficiently. Over-fetch to account for
		// results that get filtered out.
		searchLimit := limit
		if filters != nil {
			searchLimit = limit * 10
		}
		results, err := s.vector().Search(queryEmb, searchLimit)
		if err != nil {
			// A failing HNSW lookup signals a broken index (stale graph,
			// dimension drift, corrupt state). Propagate instead of silently
			// degrading to a full linear scan — the fallback would mask the
			// fault as either a performance cliff or quietly wrong results.
			return nil, fmt.Errorf("hnsw search: %w", err)
		}
		if len(results) > 0 {
			fullResults, err := s.fetchSearchResultsContext(ctx, results, filters)
			if err != nil {
				return nil, err
			}
			if len(fullResults) > limit {
				fullResults = fullResults[:limit]
			}
			return fullResults, nil
		}
		// Empty HNSW result set (e.g. embeddings exist but no graph yet):
		// the linear scan still yields correct results, only slower.
	}

	return s.linearSearchVectorContext(ctx, queryEmb, limit, filters)
}

// chunkRow is the shared chunk projection used by the vector-search paths
// (HNSW fetch and linear scan). The embedding blob is scanned separately so
// the same row shape serves both paths.
type chunkRow struct {
	ChunkID    int64
	DocumentID int64
	Seq        int
	Content    string
	ChunkType  ChunkType
	ImagePath  string
	StartLine  int
	EndLine    int
	Title      string
	Path       string
	Collection string
}

// searchResult projects a chunk row into a SearchResult without a score;
// callers assign Score themselves (cosine in the linear scan, VectorResult in
// the HNSW fetch). One constructor keeps the 11 mapped fields from drifting
// between the two vector-search paths.
func (r chunkRow) searchResult() SearchResult {
	return SearchResult{
		ChunkID:    r.ChunkID,
		DocumentID: r.DocumentID,
		Seq:        r.Seq,
		Title:      r.Title,
		Path:       r.Path,
		Collection: r.Collection,
		Content:    r.Content,
		ChunkType:  r.ChunkType,
		ImagePath:  r.ImagePath,
		StartLine:  r.StartLine,
		EndLine:    r.EndLine,
	}
}

// chunkRowColumns is the SELECT projection matching scanChunkRows. The leading
// COALESCE placeholder must be bound to ChunkTypeText as the first query arg.
const chunkRowColumns = `ch.id, ch.document_id, ch.seq, ch.content, ch.content_zstd,
		COALESCE(ch.chunk_type, ?), COALESCE(ch.image_path, ''),
		COALESCE(ch.start_line, 0), COALESCE(ch.end_line, 0),
		d.title, d.path, c.name`

// appendFilterClause pushes filter predicates into a query whose WHERE clause
// already has at least one condition (joined with AND). Filter errors
// propagate so invalid predicates can never silently widen the query.
func appendFilterClause(query string, filters *FilterSet, args []interface{}) (string, []interface{}, error) {
	if filters == nil {
		return query, args, nil
	}
	clause, fargs, err := filters.ToSQL()
	if err != nil {
		return "", nil, err
	}
	if clause == "" {
		return query, args, nil
	}
	return query + " AND " + clause, append(args, fargs...), nil
}

// scanChunkRows drains rows into chunk rows, transparently decompressing
// zstd content. When wantEmbedding is true, rows must carry a 13th column
// with the raw embedding blob, returned positionally in embBlobs.
func scanChunkRows(rows *sql.Rows, wantEmbedding bool) ([]chunkRow, [][]byte, error) {
	var out []chunkRow
	var embBlobs [][]byte
	for rows.Next() {
		var (
			r           chunkRow
			contentZstd []byte
			embBlob     []byte
		)
		var err error
		if wantEmbedding {
			err = rows.Scan(&r.ChunkID, &r.DocumentID, &r.Seq, &r.Content, &contentZstd, &r.ChunkType, &r.ImagePath, &r.StartLine, &r.EndLine, &r.Title, &r.Path, &r.Collection, &embBlob)
		} else {
			err = rows.Scan(&r.ChunkID, &r.DocumentID, &r.Seq, &r.Content, &contentZstd, &r.ChunkType, &r.ImagePath, &r.StartLine, &r.EndLine, &r.Title, &r.Path, &r.Collection)
		}
		if err != nil {
			return nil, nil, fmt.Errorf("scan chunk row: %w", err)
		}
		if r.Content, err = decodeChunkText(r.Content, contentZstd, fmt.Sprintf("chunk %d", r.ChunkID)); err != nil {
			return nil, nil, err
		}
		out = append(out, r)
		if wantEmbedding {
			embBlobs = append(embBlobs, embBlob)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("iterate chunk rows: %w", err)
	}
	return out, embBlobs, nil
}

// scoredChunk is one candidate kept by the bounded top-K heap in the linear
// vector scan. Min-heap ordering keeps the worst retained score at index 0 so
// a better candidate can evict it in O(log limit).
type scoredChunk struct {
	SearchResult
	score float64
}

type scoredChunkHeap []scoredChunk

func (h scoredChunkHeap) Len() int           { return len(h) }
func (h scoredChunkHeap) Less(i, j int) bool { return h[i].score < h[j].score }
func (h scoredChunkHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }

func (h *scoredChunkHeap) Push(x any) { *h = append(*h, x.(scoredChunk)) }

func (h *scoredChunkHeap) Pop() any {
	old := *h
	n := len(old)
	x := old[n-1]
	*h = old[:n-1]
	return x
}

func (s *Store) linearSearchVectorContext(ctx context.Context, queryEmb []float32, limit int, filters *FilterSet) ([]SearchResult, error) {
	if limit <= 0 {
		return []SearchResult{}, nil
	}
	sqlQuery := `SELECT ` + chunkRowColumns + `, ch.embedding
		 FROM chunks ch
		 JOIN documents d ON d.id = ch.document_id
		 JOIN collections c ON c.id = d.collection_id
		 WHERE ch.embedding IS NOT NULL`
	args := []interface{}{ChunkTypeText}
	sqlQuery, args, err := appendFilterClause(sqlQuery, filters, args)
	if err != nil {
		return nil, err
	}

	rows, err := s.db.QueryContext(ctx, sqlQuery, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	// Stream rows into a bounded min-heap instead of materializing every
	// embedding BLOB and sorting the whole table: only the best `limit`
	// candidates are retained, so memory stays flat for large corpora.
	h := &scoredChunkHeap{}
	heap.Init(h)
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var (
			r           chunkRow
			contentZstd []byte
			embBlob     []byte
		)
		if err := rows.Scan(&r.ChunkID, &r.DocumentID, &r.Seq, &r.Content, &contentZstd, &r.ChunkType, &r.ImagePath, &r.StartLine, &r.EndLine, &r.Title, &r.Path, &r.Collection, &embBlob); err != nil {
			return nil, fmt.Errorf("scan chunk row: %w", err)
		}
		var err error
		if r.Content, err = decodeChunkText(r.Content, contentZstd, fmt.Sprintf("chunk %d", r.ChunkID)); err != nil {
			return nil, err
		}
		score := cosineSimilarity(queryEmb, decodeEmbedding(embBlob))
		cand := scoredChunk{SearchResult: r.searchResult(), score: score}
		if h.Len() < limit {
			heap.Push(h, cand)
		} else if score > (*h)[0].score {
			heap.Pop(h)
			heap.Push(h, cand)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate chunk rows: %w", err)
	}

	// Pop worst-first and fill from the end so results come out best-first.
	results := make([]SearchResult, h.Len())
	for i := len(results) - 1; i >= 0; i-- {
		top := heap.Pop(h).(scoredChunk)
		top.SearchResult.Score = top.score
		results[i] = top.SearchResult
	}
	return results, nil
}

// fetchSearchResultsContext fetches full SearchResult data for HNSW results.
// Filters are pushed into the SQL WHERE clause so the DB handles filtering.
func (s *Store) fetchSearchResultsContext(ctx context.Context, results []VectorResult, filters *FilterSet) ([]SearchResult, error) {
	if len(results) == 0 {
		return nil, nil
	}

	// HNSW can hand back more IDs than SQLite's host-parameter limit when a
	// large -l is combined with filters (searchLimit = limit*10). Fetch in
	// batchSize-sized groups so no single IN (...) exceeds that limit.
	ids := make([]int64, 0, len(results))
	seen := make(map[int64]struct{}, len(results))
	for _, r := range results {
		if _, ok := seen[r.ChunkID]; ok {
			continue
		}
		seen[r.ChunkID] = struct{}{}
		ids = append(ids, r.ChunkID)
	}

	fetched := make(map[int64]chunkRow, len(ids))
	const batchSize = 500
	for i := 0; i < len(ids); i += batchSize {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		end := i + batchSize
		if end > len(ids) {
			end = len(ids)
		}
		batchIDs := ids[i:end]

		args := make([]interface{}, 0, len(batchIDs)+1)
		args = append(args, ChunkTypeText)
		for _, id := range batchIDs {
			args = append(args, id)
		}

		query := `SELECT ` + chunkRowColumns + `
			 FROM chunks ch
			 JOIN documents d ON d.id = ch.document_id
			 JOIN collections c ON c.id = d.collection_id
			 WHERE ch.id IN (` + sqlPlaceholders(len(batchIDs)) + `)`
		query, args, err := appendFilterClause(query, filters, args)
		if err != nil {
			return nil, fmt.Errorf("fetch search results filters: %w", err)
		}

		rows, err := s.db.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, fmt.Errorf("fetch search results query: %w", err)
		}
		chunkRows, _, err := scanChunkRows(rows, false)
		rows.Close()
		if err != nil {
			return nil, fmt.Errorf("fetch search results: %w", err)
		}
		for _, cr := range chunkRows {
			fetched[cr.ChunkID] = cr
		}
	}

	// Preserve HNSW ordering while excluding chunks that failed filters or were deleted
	out := make([]SearchResult, 0, len(results))
	for _, r := range results {
		cr, ok := fetched[r.ChunkID]
		if !ok {
			continue
		}
		result := cr.searchResult()
		result.ChunkID, result.Score = r.ChunkID, r.Score
		out = append(out, result)
	}
	return out, nil
}

// --- Helpers ---

func encodeEmbedding(v []float32) []byte {
	if v == nil {
		return nil
	}
	buf := make([]byte, len(v)*4)
	for i, f := range v {
		binary.LittleEndian.PutUint32(buf[i*4:], math.Float32bits(f))
	}
	return buf
}

func decodeEmbedding(b []byte) []float32 {
	n := len(b) / 4
	v := make([]float32, n)
	for i := 0; i < n; i++ {
		v[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[i*4:]))
	}
	return v
}

func cosineSimilarity(a, b []float32) float64 {
	if len(a) != len(b) || len(a) == 0 {
		return 0
	}
	sim := vek32.CosineSimilarity(a, b)
	// NaN on zero-magnitude inputs; guard to keep prior behavior.
	if math.IsNaN(float64(sim)) {
		return 0
	}
	return float64(sim)
}

// AutocompleteTerms returns matching terms with the given prefix from the FTS vocab table.
