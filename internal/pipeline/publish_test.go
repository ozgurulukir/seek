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

// cancelingDocEmbedder answers every call with vec until cancelOnCall
// (1-based), where it cancels the pass context and reports the cancellation
// — an interrupt landing mid-pass, after the first batch was saved.
type cancelingDocEmbedder struct {
	vec          []float32
	cancelOnCall int
	calls        int
	cancel       context.CancelFunc
}

func (e *cancelingDocEmbedder) EmbedDocumentsContext(ctx context.Context, texts []string) ([][]float32, error) {
	e.calls++
	if e.calls == e.cancelOnCall {
		e.cancel()
		return nil, ctx.Err()
	}
	out := make([][]float32, len(texts))
	for i := range out {
		out[i] = e.vec
	}
	return out, nil
}

// TestEmbedPending_ForceDeferredCanceledPassPublishesSavedVectors pins the
// cancelled variant of the interrupted deferred pass: an interrupt after the
// first batch was saved leaves SQLite holding vectors the graph never
// received, and a later incremental sync never repairs IDs already in the
// graph — so the pass must publish them under a detached context while
// still reporting the cancellation. The graph is asserted directly:
// searching through the store would fall back to a linear scan and hide a
// stale graph.
func TestEmbedPending_ForceDeferredCanceledPassPublishesSavedVectors(t *testing.T) {
	const (
		total       = 31 // one realtime batch of 25 is saved, then the interrupt lands on the remaining 6
		savedBefore = 25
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
	provider := &cancelingDocEmbedder{vec: before}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	provider.cancel = cancel
	p := New(cfg, db, nil, embed.Provider{Document: provider, Capabilities: embed.Capabilities{RealtimeEmbeddings: true}})
	var log captureLogger
	if err := p.embedPendingContext(ctx, Options{VectorIndex: true}, &log); err != nil {
		t.Fatalf("baseline pass: %v", err)
	}
	if idx.Len() != total {
		t.Fatalf("graph holds %d vectors after the baseline pass, want %d", idx.Len(), total)
	}

	// The forced pass switches vectors; the interrupt lands on the second
	// batch of the first page.
	provider.vec = after
	provider.cancelOnCall = provider.calls + 2
	err = p.embedPendingContext(ctx, Options{Force: true, VectorIndex: true}, &log)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled force pass = %v, want the context cancellation", err)
	}
	if !strings.Contains(log.buf.String(), "publishing the 25 chunk(s) saved before the interrupt") {
		t.Fatalf("log does not report the deferred publish: %q", log.buf.String())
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
	if reembedded != savedBefore {
		t.Fatalf("graph serves the new vector for %d of %d chunks, want the %d saved before the interrupt", reembedded, len(hits), savedBefore)
	}
}

// interruptOnAddIndex cancels the pass context from inside the graph
// rebuild — an interrupt that lands while the pass-final publish is already
// running, after the last batch was saved. The rebuild honors cancellation,
// so this is the variant an "already cancelled" check cannot see.
type interruptOnAddIndex struct {
	store.VectorIndex
	cancel context.CancelFunc
	armed  bool
}

func (i *interruptOnAddIndex) Add(id int64, vector []float32) error {
	if err := i.VectorIndex.Add(id, vector); err != nil {
		return err
	}
	if i.armed {
		i.armed = false
		i.cancel()
	}
	return nil
}

// TestEmbedPending_ForceDeferredInterruptDuringPublish pins the other
// timing of the interrupted deferred pass: the interrupt lands after the
// last batch was saved, while the pass-final rebuild is already running. A
// rebuild on the caller's context is cancelled and discards its candidate,
// which ends the pass with every vector saved and none published — the stale
// state the test above covers, reached one step later. The publish must
// outlive the interrupt.
func TestEmbedPending_ForceDeferredInterruptDuringPublish(t *testing.T) {
	const total = 31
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
	before, after := []float32{1, 0}, []float32{0, 1}
	provider := &cancelingDocEmbedder{vec: before}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	graph := &interruptOnAddIndex{VectorIndex: idx, cancel: cancel}
	db.SetVectorIndex(graph)
	p := New(cfg, db, nil, embed.Provider{Document: provider, Capabilities: embed.Capabilities{RealtimeEmbeddings: true}})
	var log captureLogger
	if err := p.embedPendingContext(ctx, Options{VectorIndex: true}, &log); err != nil {
		t.Fatalf("baseline pass: %v", err)
	}

	// The forced pass embedders every chunk; the interrupt fires on the
	// first vector of the pass-final rebuild.
	provider.vec = after
	graph.armed = true
	err = p.embedPendingContext(ctx, Options{Force: true, VectorIndex: true}, &log)
	if !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatalf("the interrupt never reached the context (pass err: %v)", err)
	}
	if err != nil {
		t.Fatalf("forced pass = %v, want the publish to finish after the interrupt", err)
	}
	// The pass itself completed, so only the publish-time line applies — and
	// it must say why the process kept running after the interrupt.
	if out := log.buf.String(); !strings.Contains(out, "interrupted while publishing the vector index; the publish was completed") {
		t.Fatalf("log does not report the interrupted publish: %q", out)
	}
	if out := log.buf.String(); strings.Contains(out, "saved before the interrupt") {
		t.Fatalf("log reports an interrupt during embedding, but every chunk was embedded: %q", out)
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
	if reembedded != total {
		t.Fatalf("graph serves the new vector for %d of %d chunks, want all %d: the rebuild was cut short by the interrupt", reembedded, len(hits), total)
	}
}

// TestPublishContext pins which passes owe a publish that outlives the
// caller's context. The decision cannot depend on the context's state when
// it is made: an interrupt may just as well land during the rebuild.
func TestPublishContext(t *testing.T) {
	tests := []struct {
		name         string
		deferred     bool
		saved        int
		interrupted  bool
		wantDetached bool
	}{
		{"deferred pass with saved vectors", true, 25, false, true},
		{"deferred pass with saved vectors, already interrupted", true, 25, true, true},
		{"deferred pass with nothing saved", true, 0, true, false},
		{"eager pass", false, 25, true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tt.interrupted {
				cancel()
			}
			got, detached := publishContext(ctx, tt.deferred, tt.saved)
			if detached != tt.wantDetached {
				t.Errorf("publishContext(deferred=%t, saved=%d, interrupted=%t) detached = %t, want %t",
					tt.deferred, tt.saved, tt.interrupted, detached, tt.wantDetached)
			}
			// An interrupt after the decision — during the publish — must
			// not reach a detached publish.
			cancel()
			if live := got.Err() == nil; live != tt.wantDetached {
				t.Errorf("publishContext(deferred=%t, saved=%d, interrupted=%t) context live after a later interrupt = %t, want %t",
					tt.deferred, tt.saved, tt.interrupted, live, tt.wantDetached)
			}
		})
	}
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
