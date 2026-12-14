package pipeline

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ozgurulukir/seek/internal/config"
	"github.com/ozgurulukir/seek/internal/embed"
	"github.com/ozgurulukir/seek/internal/store"
)

// scriptedBatchEmbedder hands every text the current vec back, recording the
// texts it saw so batch-mode tests can assert what crossed the provider.
// calls records each segment's size; failOnCall (1-based, 0 = never) makes
// that segment fail.
type scriptedBatchEmbedder struct {
	vec        []float32
	texts      []string
	calls      []int
	failOnCall int
	err        error
}

func (b *scriptedBatchEmbedder) BatchEmbedAsyncContext(ctx context.Context, texts []string, onProgress func(string, time.Duration), warn embed.WarnLogger) ([][]float32, error) {
	b.calls = append(b.calls, len(texts))
	if b.failOnCall > 0 && len(b.calls) == b.failOnCall {
		if b.err != nil {
			return nil, b.err
		}
		return nil, errBatchScripted
	}
	b.texts = append(b.texts, texts...)
	out := make([][]float32, len(texts))
	for i := range out {
		out[i] = b.vec
	}
	return out, nil
}

var errBatchScripted = &scriptedBatchError{}

type scriptedBatchError struct{}

func (e *scriptedBatchError) Error() string { return "scripted batch failure" }

// batchTestPipeline wires a real store with a real vector index and a fake
// async-batch provider, the full composition the batch embed pass needs to
// exercise SQLite persistence plus graph publication end to end.
func batchTestPipeline(t *testing.T, db *store.Store, batch *scriptedBatchEmbedder) (*Pipeline, store.VectorIndex) {
	t.Helper()
	cfg := appConfigFor(t, func(c *config.Config) {
		c.Embedding.Model = "model-b"
		c.Embedding.Dimensions = len(batch.vec)
		c.Embedding.APIKey = "test-key"
	})
	idx, err := store.NewVectorIndex(cfg)
	if err != nil {
		t.Fatalf("NewVectorIndex: %v", err)
	}
	db.SetVectorIndex(idx)
	// The batch branch guards on a non-nil Document client even though batch
	// mode never calls it; hand it a mock so the guard passes.
	p := New(cfg, db, nil, embed.Provider{
		Document:     &mockDocEmbedder{vec: batch.vec},
		Batch:        batch,
		Capabilities: embed.Capabilities{AsyncBatch: true},
	})
	return p, idx
}

// TestEmbedPending_BatchModePublishesVectorIndex pins the batch pass's
// publish half: a force pass defers the graph update and persists vectors to
// SQLite only, and no later incremental sync repairs the graph because the
// changed IDs are already present in it — so the pass itself must publish
// (full rebuild under force) or search keeps serving the stale vectors.
func TestEmbedPending_BatchModePublishesVectorIndex(t *testing.T) {
	db := newPipelineStore(t)
	batch := &scriptedBatchEmbedder{vec: []float32{1, 0}}
	p, idx := batchTestPipeline(t, db, batch)
	chunk, err := db.GetChunksWithoutEmbeddingContext(context.Background(), false)
	if err != nil {
		t.Fatalf("fetch pending: %v", err)
	}
	if len(chunk) != 1 {
		t.Fatalf("expected one seeded pending chunk, got %d", len(chunk))
	}

	var log captureLogger
	// First pass: the initial embed claims the profile and populates the
	// graph with the first vector.
	if err := p.embedPendingContext(context.Background(), Options{Batch: true, VectorIndex: true}, &log); err != nil {
		t.Fatalf("initial batch pass: %v", err)
	}
	if len(batch.texts) != 1 || batch.texts[0] != "hello world content" {
		t.Fatalf("provider texts = %v, want the seeded chunk content", batch.texts)
	}

	// Second pass: the embedding model changes its output (same space) and a
	// force batch re-embeds the chunk. The graph must end up serving the new
	// vector, not the persisted-only stale one.
	batch.vec = []float32{0, 1}
	if err := p.embedPendingContext(context.Background(), Options{Batch: true, VectorIndex: true, Force: true}, &log); err != nil {
		t.Fatalf("force batch pass: %v", err)
	}

	remaining, err := db.GetChunksWithoutEmbeddingContext(context.Background(), false)
	if err != nil {
		t.Fatalf("fetch remaining: %v", err)
	}
	if len(remaining) != 0 {
		t.Fatalf("expected no pending chunks after the force pass, got %d", len(remaining))
	}
	graphHits, err := idx.Search([]float32{0, 1}, 1)
	if err != nil {
		t.Fatalf("graph search: %v", err)
	}
	if len(graphHits) != 1 || graphHits[0].ChunkID != chunk[0].ID || graphHits[0].Score < 0.99 {
		t.Fatalf("graph search after force batch = %v, want chunk %d at ~1.0", graphHits, chunk[0].ID)
	}
	hits, err := db.SearchVectorContext(context.Background(), []float32{0, 1}, 1, nil)
	if err != nil {
		t.Fatalf("vector search: %v", err)
	}
	if len(hits) != 1 || hits[0].ChunkID != chunk[0].ID || hits[0].Score < 0.99 {
		t.Fatalf("vector search after force batch = %v, want chunk %d at ~1.0 (the graph must serve the re-embedded vector)", hits, chunk[0].ID)
	}
}

// TestEmbedPending_BatchModeIncrementalPublish pins the non-force batch pass:
// the eager per-batch publish already puts fresh IDs into the graph, and the
// pass-final incremental sync keeps it consistent without a full rebuild.
func TestEmbedPending_BatchModeIncrementalPublish(t *testing.T) {
	db := newPipelineStore(t)
	batch := &scriptedBatchEmbedder{vec: []float32{0.5, 0.5}}
	p, idx := batchTestPipeline(t, db, batch)

	var log captureLogger
	if err := p.embedPendingContext(context.Background(), Options{Batch: true, VectorIndex: true}, &log); err != nil {
		t.Fatalf("batch pass: %v", err)
	}
	// Assert on the graph directly: SearchVectorContext falls back to a
	// linear scan when the graph is empty and would hide a missed publish.
	if idx.Len() != 1 {
		t.Fatalf("graph holds %d vectors after incremental batch pass, want 1", idx.Len())
	}
	graphHits, err := idx.Search([]float32{0.5, 0.5}, 1)
	if err != nil {
		t.Fatalf("graph search: %v", err)
	}
	if len(graphHits) != 1 || graphHits[0].Score < 0.99 {
		t.Fatalf("graph search after batch pass = %v, want a hit at ~1.0", graphHits)
	}
	hits, err := db.SearchVectorContext(context.Background(), []float32{0.5, 0.5}, 1, nil)
	if err != nil {
		t.Fatalf("vector search: %v", err)
	}
	if len(hits) != 1 || hits[0].Score < 0.99 {
		t.Fatalf("vector search after batch pass = %v, want a hit at ~1.0", hits)
	}
}

// TestEmbedPending_ForceRealtimeDefersThenRebuilds pins the deferred pass
// contract end to end: a force realtime pass persists batches to SQLite
// without touching the graph mid-pass, then the pass-final syncVectorIndex
// publishes one complete graph — leaving search consistent even though no
// eager add ever ran.
func TestEmbedPending_ForceRealtimeDefersThenRebuilds(t *testing.T) {
	db := newPipelineStore(t)
	cfg := appConfigFor(t, func(c *config.Config) {
		c.Embedding.Model = "model-b"
		c.Embedding.Dimensions = 2
		c.Embedding.APIKey = "test-key"
	})
	idx, err := store.NewVectorIndex(cfg)
	if err != nil {
		t.Fatalf("NewVectorIndex: %v", err)
	}
	db.SetVectorIndex(idx)
	mock := &mockDocEmbedder{vec: []float32{1, 0}}
	p := New(cfg, db, nil, embed.Provider{Document: mock, Capabilities: embed.Capabilities{RealtimeEmbeddings: true}})

	var log captureLogger
	if err := p.embedPendingContext(context.Background(), Options{Force: true, VectorIndex: true}, &log); err != nil {
		t.Fatalf("force realtime pass: %v", err)
	}
	if !strings.Contains(log.buf.String(), "Syncing vector index...") {
		t.Errorf("pass log = %q, want the final graph publish", log.buf.String())
	}
	// Assert on the graph directly: SearchVectorContext falls back to a
	// linear scan when the graph is empty and would hide a missed rebuild.
	if idx.Len() != 1 {
		t.Fatalf("graph holds %d vectors after deferred pass, want 1", idx.Len())
	}
	graphHits, err := idx.Search([]float32{1, 0}, 1)
	if err != nil {
		t.Fatalf("graph search: %v", err)
	}
	if len(graphHits) != 1 || graphHits[0].Score < 0.99 {
		t.Fatalf("graph search = %v, want the embedded chunk at ~1.0 after the pass-final rebuild", graphHits)
	}
	hits, err := db.SearchVectorContext(context.Background(), []float32{1, 0}, 1, nil)
	if err != nil {
		t.Fatalf("vector search: %v", err)
	}
	if len(hits) != 1 || hits[0].Score < 0.99 {
		t.Fatalf("search = %v, want the embedded chunk at ~1.0 after the pass-final rebuild", hits)
	}
}

// addPendingTexts inserts n pending text chunks with distinct contents
// ("chunk-<i>") into the seeded notes collection.
func addPendingTexts(t *testing.T, db *store.Store, n int) {
	t.Helper()
	col, err := db.GetCollectionByName("notes")
	if err != nil {
		t.Fatalf("get collection: %v", err)
	}
	for i := 0; i < n; i++ {
		docID, err := db.UpsertDocument(col.ID, fmt.Sprintf("seg%d.md", i), "Note", fmt.Sprintf("seg-h%d", i), 1.0, 1)
		if err != nil {
			t.Fatalf("upsert doc %d: %v", i, err)
		}
		if err := db.InsertChunk(docID, 0, fmt.Sprintf("chunk-%d", i), nil); err != nil {
			t.Fatalf("insert chunk %d: %v", i, err)
		}
	}
}

// TestBatchPassSegmentsPendingSet pins #266: the async batch pass streams
// keyset pages and flushes bounded segments instead of materializing the
// whole pending set for one provider job. With pageSize=2 and
// segmentSize=3 over 10 pending chunks (1 seeded + 9 added), the provider
// must see segments of 3+3+3+1, in order, and nothing stays pending.
func TestBatchPassSegmentsPendingSet(t *testing.T) {
	db := newPipelineStore(t)
	addPendingTexts(t, db, 9)
	batch := &scriptedBatchEmbedder{vec: []float32{1, 0}}
	p, _ := batchTestPipeline(t, db, batch)
	p.pageSize = 2
	p.batchSegmentSize = 3

	var log captureLogger
	if err := p.embedPendingContext(context.Background(), Options{Batch: true, VectorIndex: true}, &log); err != nil {
		t.Fatalf("batch pass: %v", err)
	}
	wantCalls := []int{3, 3, 3, 1}
	if len(batch.calls) != len(wantCalls) {
		t.Fatalf("provider calls = %v, want segments %v", batch.calls, wantCalls)
	}
	for i, want := range wantCalls {
		if batch.calls[i] != want {
			t.Errorf("segment %d size = %d, want %d", i, batch.calls[i], want)
		}
	}
	if len(batch.texts) != 10 {
		t.Fatalf("provider texts = %d, want 10", len(batch.texts))
	}
	if batch.texts[0] != "hello world content" {
		t.Errorf("first text = %q, want the seeded chunk (id order preserved)", batch.texts[0])
	}
	remaining, err := db.GetChunksWithoutEmbeddingContext(context.Background(), false)
	if err != nil {
		t.Fatalf("fetch remaining: %v", err)
	}
	if len(remaining) != 0 {
		t.Errorf("expected no pending chunks after segmented pass, got %d", len(remaining))
	}
	if got := strings.Count(log.buf.String(), "Using Batch API"); got != 1 {
		t.Errorf("batch banner printed %d times over 4 segments, want exactly 1 (pass level)", got)
	}
}

// TestBatchPassSegmentByteBound pins the byte side of the segment bound: a
// tiny byte budget flushes a segment per chunk even under the count bound.
func TestBatchPassSegmentByteBound(t *testing.T) {
	db := newPipelineStore(t)
	addPendingTexts(t, db, 2)
	batch := &scriptedBatchEmbedder{vec: []float32{1, 0}}
	p, _ := batchTestPipeline(t, db, batch)
	p.batchSegmentBytes = 4 // every chunk's content is longer than 4 bytes

	var log captureLogger
	if err := p.embedPendingContext(context.Background(), Options{Batch: true, VectorIndex: true}, &log); err != nil {
		t.Fatalf("batch pass: %v", err)
	}
	if len(batch.calls) != 3 {
		t.Errorf("provider calls = %v, want one segment per chunk (3)", batch.calls)
	}
}

// TestBatchPassSegmentFailurePublishesDeferredPrefix pins the failure
// semantics of segmentation: when segment 2 of a deferred (force) pass
// fails, segment 1 is persisted AND published to the graph, the error is
// returned, and the remaining chunks stay pending for retry.
func TestBatchPassSegmentFailurePublishesDeferredPrefix(t *testing.T) {
	db := newPipelineStore(t)
	addPendingTexts(t, db, 5) // 6 pending total
	batch := &scriptedBatchEmbedder{vec: []float32{1, 0}, failOnCall: 2}
	p, idx := batchTestPipeline(t, db, batch)
	p.batchSegmentSize = 2 // segments: 2 + 2 + 2; second fails

	var log captureLogger
	err := p.embedPendingContext(context.Background(), Options{Batch: true, VectorIndex: true, Force: true}, &log)
	if err == nil {
		t.Fatal("pass must return the segment failure")
	}
	if !strings.Contains(err.Error(), "scripted batch failure") {
		t.Errorf("error = %v, want the scripted segment failure", err)
	}
	remaining, err := db.GetChunksWithoutEmbeddingContext(context.Background(), false)
	if err != nil {
		t.Fatalf("fetch remaining: %v", err)
	}
	if len(remaining) != 4 {
		t.Errorf("pending after failure = %d, want 4 (first segment saved)", len(remaining))
	}
	if idx.Len() != 2 {
		t.Errorf("graph len = %d, want 2 (deferred prefix published despite failure)", idx.Len())
	}
}

// TestBatchPassSkipsImagesAndPreservesSplit pins the multimodal-vs-text
// accounting under streaming: image chunks never cross the provider, the
// WARN still fires, and an images-only remainder completes without a
// provider call.
func TestBatchPassSkipsImagesAndPreservesSplit(t *testing.T) {
	db := newPipelineStore(t)
	col, err := db.GetCollectionByName("notes")
	if err != nil {
		t.Fatalf("get collection: %v", err)
	}
	docID, err := db.UpsertDocument(col.ID, "pic.md", "Pic", "pic-h", 1.0, 1)
	if err != nil {
		t.Fatalf("upsert doc: %v", err)
	}
	if err := db.InsertImageChunk(docID, 0, "an image", "/tmp/pic.png", nil); err != nil {
		t.Fatalf("insert image chunk: %v", err)
	}
	batch := &scriptedBatchEmbedder{vec: []float32{1, 0}}
	p, _ := batchTestPipeline(t, db, batch)

	var log captureLogger
	if err := p.embedPendingContext(context.Background(), Options{Batch: true, VectorIndex: true}, &log); err != nil {
		t.Fatalf("batch pass: %v", err)
	}
	if len(batch.texts) != 1 || batch.texts[0] != "hello world content" {
		t.Errorf("provider texts = %v, want only the text chunk", batch.texts)
	}
	if !strings.Contains(log.buf.String(), "1 image chunks skipped") {
		t.Errorf("log = %q, want the image-skip WARN", log.buf.String())
	}

	// Second pass: only the image chunk remains pending. No provider call,
	// no error.
	callsBefore := len(batch.calls)
	var log2 captureLogger
	if err := p.embedPendingContext(context.Background(), Options{Batch: true, VectorIndex: true}, &log2); err != nil {
		t.Fatalf("images-only batch pass: %v", err)
	}
	if len(batch.calls) != callsBefore {
		t.Errorf("images-only pass called provider %d times, want 0", len(batch.calls)-callsBefore)
	}
	if got := strings.Count(log2.buf.String(), "Using Batch API"); got != 0 {
		t.Errorf("images-only pass printed the batch banner %d times, want 0 (no segment flushed)", got)
	}
}

// TestPendingPageSize pins the page-size derivation: the default chunk
// size keeps the batch-500 page, larger configured chunks shrink the page
// so one in-flight page stays within roughly one segment's byte budget,
// and a degenerate MaxSize falls back to the default page.
func TestPendingPageSize(t *testing.T) {
	cases := []struct {
		maxSize int
		want    int
	}{
		{0, batchPendingChunkPage},
		{-1, batchPendingChunkPage},
		{1000, batchPendingChunkPage},
		{100 << 10, 81}, // 8 MiB / 100 KiB = 81.9 -> 81
		{batchSegmentMaxBytes, 1},
		{batchSegmentMaxBytes * 2, 1},
	}
	for _, tc := range cases {
		if got := pendingPageSize(tc.maxSize); got != tc.want {
			t.Errorf("pendingPageSize(%d) = %d, want %d", tc.maxSize, got, tc.want)
		}
	}
}

// TestNewDerivesPageSizeFromChunkMaxSize pins the New() wiring: the
// configured Chunk.MaxSize reaches the pipeline's pageSize field (the
// pure derivation alone would not catch a disconnected New), and a nil
// config keeps the default page.
func TestNewDerivesPageSizeFromChunkMaxSize(t *testing.T) {
	cfg := &config.AppConfig{Config: config.Config{}}
	cfg.Config.Chunk.MaxSize = 100 << 10
	if got := New(cfg, nil, nil, embed.Provider{}).pageSize; got != 81 {
		t.Errorf("New with 100 KiB MaxSize: pageSize = %d, want 81", got)
	}
	if got := New(nil, nil, nil, embed.Provider{}).pageSize; got != batchPendingChunkPage {
		t.Errorf("New with nil cfg: pageSize = %d, want %d", got, batchPendingChunkPage)
	}
}

// TestBatchSegmentChunksForDimensions pins the dimension-aware segment
// bound: at realistic dimensions the 2000-chunk maximum is unchanged, at
// extreme dimensions the segment shrinks so one job's result payload stays
// under half the embed client's download cap, and an absurd dimension
// value cannot overflow the per-vector size multiplication.
func TestBatchSegmentChunksForDimensions(t *testing.T) {
	cases := []struct {
		dims int
		want int
	}{
		{0, batchSegmentMaxChunks},
		{-1, batchSegmentMaxChunks},
		{1024, batchSegmentMaxChunks},
		{4096, batchSegmentMaxChunks},
		{4194, batchSegmentMaxChunks}, // last dim before dropping below batchSegmentMaxChunks
		{4195, 1999},                  // first dim below batchSegmentMaxChunks
		{8192, 1024},
		{16384, 512},
		{8388608, 1}, // exact budget/batchDownloadBytesPerFloat boundary
		{1 << 30, 1},
	}
	for _, tc := range cases {
		if got := batchSegmentChunksForDimensions(tc.dims); got != tc.want {
			t.Errorf("batchSegmentChunksForDimensions(%d) = %d, want %d", tc.dims, got, tc.want)
		}
	}
}

// TestNewDerivesBatchSegmentSizeFromDimensions pins the New() wiring: the
// configured embedding dimensions reach the pipeline's batchSegmentSize
// field (the pure derivation alone would not catch a disconnected New),
// and a nil config or omitted dimensions keep the default segment bound.
func TestNewDerivesBatchSegmentSizeFromDimensions(t *testing.T) {
	cfg := &config.AppConfig{Config: config.Config{}}
	cfg.Config.Embedding.Dimensions = 16384
	if got := New(cfg, nil, nil, embed.Provider{}).batchSegmentSize; got != 512 {
		t.Errorf("New with 16384 dims: batchSegmentSize = %d, want 512", got)
	}
	defaultCfg := &config.AppConfig{Config: config.Config{}}
	if got := New(defaultCfg, nil, nil, embed.Provider{}).batchSegmentSize; got != batchSegmentMaxChunks {
		t.Errorf("New with omitted dims: batchSegmentSize = %d, want %d", got, batchSegmentMaxChunks)
	}
	if got := New(nil, nil, nil, embed.Provider{}).batchSegmentSize; got != batchSegmentMaxChunks {
		t.Errorf("New with nil cfg: batchSegmentSize = %d, want %d", got, batchSegmentMaxChunks)
	}
}

// TestBatchPassExactSegmentMultiple pins the boundary where the pending
// count is an exact multiple of the segment size: the final flush must not
// emit an empty provider job, and nothing stays pending.
func TestBatchPassExactSegmentMultiple(t *testing.T) {
	db := newPipelineStore(t)
	addPendingTexts(t, db, 5) // 6 pending total
	batch := &scriptedBatchEmbedder{vec: []float32{1, 0}}
	p, _ := batchTestPipeline(t, db, batch)
	p.batchSegmentSize = 3 // segments: 3 + 3 exactly

	var log captureLogger
	if err := p.embedPendingContext(context.Background(), Options{Batch: true, VectorIndex: true}, &log); err != nil {
		t.Fatalf("batch pass: %v", err)
	}
	if len(batch.calls) != 2 || batch.calls[0] != 3 || batch.calls[1] != 3 {
		t.Errorf("provider calls = %v, want [3 3] with no trailing empty segment", batch.calls)
	}
	remaining, err := db.GetChunksWithoutEmbeddingContext(context.Background(), false)
	if err != nil {
		t.Fatalf("fetch remaining: %v", err)
	}
	if len(remaining) != 0 {
		t.Errorf("expected no pending chunks after exact-multiple pass, got %d", len(remaining))
	}
}

// TestBatchPassEagerSegmentFailureKeepsPrefixInGraph pins the eager
// (non-force) failure path: segment 1 was published to the graph as it
// completed, so a segment-2 failure returns the error with the prefix
// already serving — no pass-final publish is owed.
func TestBatchPassEagerSegmentFailureKeepsPrefixInGraph(t *testing.T) {
	db := newPipelineStore(t)
	addPendingTexts(t, db, 5) // 6 pending total
	batch := &scriptedBatchEmbedder{vec: []float32{1, 0}, failOnCall: 2}
	p, idx := batchTestPipeline(t, db, batch)
	p.batchSegmentSize = 2 // segments: 2 + 2 + 2; second fails

	var log captureLogger
	err := p.embedPendingContext(context.Background(), Options{Batch: true, VectorIndex: true}, &log)
	if err == nil {
		t.Fatal("pass must return the segment failure")
	}
	remaining, err := db.GetChunksWithoutEmbeddingContext(context.Background(), false)
	if err != nil {
		t.Fatalf("fetch remaining: %v", err)
	}
	if len(remaining) != 4 {
		t.Errorf("pending after failure = %d, want 4 (first segment saved)", len(remaining))
	}
	if idx.Len() != 2 {
		t.Errorf("graph len = %d, want 2 (eager prefix already published)", idx.Len())
	}
	graphHits, err := idx.Search([]float32{1, 0}, 1)
	if err != nil {
		t.Fatalf("graph search: %v", err)
	}
	if len(graphHits) != 1 || graphHits[0].Score < 0.99 {
		t.Errorf("graph search = %v, want the saved prefix serving at ~1.0", graphHits)
	}
}
