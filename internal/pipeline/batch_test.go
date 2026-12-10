package pipeline

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ozgurulukir/seek/internal/config"
	"github.com/ozgurulukir/seek/internal/embed"
	"github.com/ozgurulukir/seek/internal/store"
)

// scriptedBatchEmbedder hands every text the current vec back, recording the
// texts it saw so batch-mode tests can assert what crossed the provider.
type scriptedBatchEmbedder struct {
	vec   []float32
	texts []string
}

func (b *scriptedBatchEmbedder) BatchEmbedAsyncContext(ctx context.Context, texts []string, onProgress func(string, time.Duration), warn embed.WarnLogger) ([][]float32, error) {
	b.texts = append(b.texts, texts...)
	out := make([][]float32, len(texts))
	for i := range out {
		out[i] = b.vec
	}
	return out, nil
}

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
