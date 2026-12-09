package pipeline

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ozgurulukir/seek/internal/config"
	"github.com/ozgurulukir/seek/internal/embed"
	"github.com/ozgurulukir/seek/internal/store"
)

// interruptingDocEmbedder answers every call with vec, except the call
// numbered failOnCall (1-based), which fails — a provider that drops out
// mid-pass.
type interruptingDocEmbedder struct {
	vec        []float32
	failOnCall int
	calls      int
}

func (e *interruptingDocEmbedder) EmbedDocumentsContext(_ context.Context, texts []string) ([][]float32, error) {
	e.calls++
	if e.calls == e.failOnCall {
		return nil, errors.New("provider down")
	}
	out := make([][]float32, len(texts))
	for i := range out {
		out[i] = e.vec
	}
	return out, nil
}

// addPendingChunks appends n more pending text chunks to the document
// newPipelineStore seeds and returns every pending chunk in id order.
func addPendingChunks(t *testing.T, db *store.Store, n int) []store.Chunk {
	t.Helper()
	seeded, err := db.GetChunksWithoutEmbeddingPageContext(context.Background(), 0, "", 0, 1, false)
	if err != nil || len(seeded) != 1 {
		t.Fatalf("seeded chunk: %v (%d)", err, len(seeded))
	}
	for i := 1; i <= n; i++ {
		if err := db.InsertChunk(seeded[0].DocumentID, i, fmt.Sprintf("extra content %d", i), nil); err != nil {
			t.Fatalf("InsertChunk %d: %v", i, err)
		}
	}
	chunks, err := db.GetChunksWithoutEmbeddingPageContext(context.Background(), 0, "", 0, n+1, false)
	if err != nil {
		t.Fatalf("pending chunks: %v", err)
	}
	if len(chunks) != n+1 {
		t.Fatalf("pending chunks = %d, want %d", len(chunks), n+1)
	}
	return chunks
}

// TestEmbedPending_ForceRealtimePublishesAfterInterruptedPass pins the
// interrupted deferred pass. A forced realtime pass saves each batch to
// SQLite without touching the graph; when the provider fails after the
// first batch, those vectors would stay unpublished — the next unforced
// pass finds nothing pending, and the incremental sync only adds IDs
// missing from the graph. The pass must publish what it saved before
// reporting the failure. The graph is asserted directly: searching through
// the store would fall back to a linear scan and hide a stale graph.
func TestEmbedPending_ForceRealtimePublishesAfterInterruptedPass(t *testing.T) {
	const (
		total          = 31 // one realtime batch of 25 is saved, then the provider fails on the remaining 6
		savedBeforeErr = 25
	)
	db := newPipelineStore(t)
	addPendingChunks(t, db, total-1)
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

	// Baseline: every chunk is embedded and already in the graph with the
	// old vector, which is what makes an unpublished replacement a stale hit.
	before, after := []float32{1, 0}, []float32{0, 1}
	provider := &interruptingDocEmbedder{vec: before}
	p := New(cfg, db, nil, embed.Provider{Document: provider, Capabilities: embed.Capabilities{RealtimeEmbeddings: true}})
	var log captureLogger
	if err := p.embedPendingContext(context.Background(), Options{VectorIndex: true}, &log); err != nil {
		t.Fatalf("baseline pass: %v", err)
	}
	if idx.Len() != total {
		t.Fatalf("graph holds %d vectors after the baseline pass, want %d", idx.Len(), total)
	}

	// The forced pass switches vectors; the provider fails on its second
	// batch of the first page.
	provider.vec = after
	provider.failOnCall = provider.calls + 2
	err = p.embedPendingContext(context.Background(), Options{Force: true, VectorIndex: true}, &log)
	if err == nil || !strings.Contains(err.Error(), "provider down") {
		t.Fatalf("interrupted force pass = %v, want the provider failure", err)
	}

	hits, err := idx.Search(after, total)
	if err != nil {
		t.Fatalf("graph search: %v", err)
	}
	reembedded := 0
	for _, hit := range hits {
		if hit.Score >= 0.99 {
			reembedded++
		}
	}
	if reembedded != savedBeforeErr {
		t.Fatalf("graph serves the new vector for %d of %d chunks, want the %d saved before the failure", reembedded, len(hits), savedBeforeErr)
	}
}
