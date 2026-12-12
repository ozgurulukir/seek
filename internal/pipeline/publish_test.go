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

var (
	staleVector = []float32{1, 0}
	freshVector = []float32{0, 1}
)

// servingVector counts how many chunks the graph serves with vec. The graph
// is searched directly: a store search falls back to a linear scan when the
// graph is stale-looking and would hide an unpublished replacement.
func servingVector(t *testing.T, idx store.VectorIndex, vec []float32, total int) int {
	t.Helper()
	hits, err := idx.Search(vec, total)
	if err != nil {
		t.Fatalf("graph search: %v", err)
	}
	n := 0
	for _, hit := range hits {
		if hit.Score >= 0.99 {
			n++
		}
	}
	return n
}

// cancelMidPassDocEmbedder answers every call with vec until cancelOnCall
// (1-based), where it cancels the pass context and reports the cancellation
// — an interrupt landing mid-pass, after the earlier batches were saved.
// With cancelOnCall unset it is a plain constant provider.
type cancelMidPassDocEmbedder struct {
	vec          []float32
	cancelOnCall int
	calls        int
	cancel       context.CancelFunc
}

func (e *cancelMidPassDocEmbedder) EmbedDocumentsContext(ctx context.Context, texts []string) ([][]float32, error) {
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

// pendingPassPipeline returns a realtime pipeline over total pending chunks
// driven by provider, and the config its embedding space is built from.
func pendingPassPipeline(t *testing.T, total int, provider embed.DocumentEmbedder) (*Pipeline, *store.Store, *config.AppConfig) {
	t.Helper()
	db := newPipelineStore(t)
	addPendingChunks(t, db, total-1)
	cfg := appConfigFor(t, func(c *config.Config) {
		c.Embedding.Model = "model-b"
		c.Embedding.Dimensions = 2
		c.Embedding.APIKey = "test-key"
	})
	return New(cfg, db, nil, embed.Provider{Document: provider, Capabilities: embed.Capabilities{RealtimeEmbeddings: true}}), db, cfg
}

// deferredPassFixture leaves every chunk embedded with staleVector and the
// graph serving it, so a forced pass that switches the provider to
// freshVector is a replacement whose missing publish is a stale hit.
type deferredPassFixture struct {
	idx      store.VectorIndex
	provider *cancelMidPassDocEmbedder
	pipeline *Pipeline
}

func newDeferredPassFixture(t *testing.T, total int) deferredPassFixture {
	t.Helper()
	provider := &cancelMidPassDocEmbedder{vec: staleVector}
	p, db, cfg := pendingPassPipeline(t, total, provider)
	idx, err := store.NewVectorIndex(cfg)
	if err != nil {
		t.Fatalf("NewVectorIndex: %v", err)
	}
	db.SetVectorIndex(idx)
	var log captureLogger
	if err := p.embedPendingContext(context.Background(), Options{VectorIndex: true}, &log); err != nil {
		t.Fatalf("baseline pass: %v", err)
	}
	if idx.Len() != total {
		t.Fatalf("graph holds %d vectors after the baseline pass, want %d", idx.Len(), total)
	}
	return deferredPassFixture{idx: idx, provider: provider, pipeline: p}
}

// cancelOnPublishLogger cancels the pass context when the pass-final publish
// is announced — an interrupt landing at the start of the graph rebuild,
// after every batch was saved. The rebuild honors cancellation, so this is
// the timing an "already cancelled" check cannot see.
type cancelOnPublishLogger struct {
	captureLogger
	cancel context.CancelFunc
	armed  bool
}

func (l *cancelOnPublishLogger) Printf(format string, args ...any) {
	l.captureLogger.Printf(format, args...)
	if l.armed && format == "Syncing vector index..." {
		l.armed = false
		l.cancel()
	}
}

// TestEmbedPending_ForceDeferredCanceledPassPublishesSavedVectors pins the
// cancelled variant of the interrupted deferred pass: an interrupt after the
// first batch was saved leaves SQLite holding vectors the graph never
// received, and a later incremental sync never repairs IDs already in the
// graph — so the pass must publish them under a detached context while
// still reporting the cancellation.
func TestEmbedPending_ForceDeferredCanceledPassPublishesSavedVectors(t *testing.T) {
	const (
		total       = 31 // one realtime batch of 25 is saved, then the interrupt lands on the remaining 6
		savedBefore = 25
	)
	f := newDeferredPassFixture(t, total)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.provider.cancel = cancel

	f.provider.vec = freshVector
	f.provider.cancelOnCall = f.provider.calls + 2
	var log captureLogger
	err := f.pipeline.embedPendingContext(ctx, Options{Force: true, VectorIndex: true}, &log)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled force pass = %v, want the context cancellation", err)
	}
	if !strings.Contains(log.buf.String(), "publishing the 25 chunk(s) saved before the interrupt") {
		t.Fatalf("log does not report the deferred publish: %q", log.buf.String())
	}
	if n := servingVector(t, f.idx, freshVector, total); n != savedBefore {
		t.Fatalf("graph serves the new vector for %d of %d chunks, want the %d saved before the interrupt", n, total, savedBefore)
	}
}

// TestEmbedPending_ForceDeferredInterruptDuringPublish pins the other
// timing of the interrupted deferred pass: the interrupt lands after the
// last batch was saved, as the pass-final rebuild starts. A rebuild on the
// caller's context is cancelled and discards its candidate, which ends the
// pass with every vector saved and none published — the stale state the
// test above covers, reached one step later. The real index keeps the
// rebuild on the off-side path production uses.
func TestEmbedPending_ForceDeferredInterruptDuringPublish(t *testing.T) {
	const total = 31
	f := newDeferredPassFixture(t, total)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	log := &cancelOnPublishLogger{cancel: cancel}

	f.provider.vec = freshVector
	log.armed = true
	err := f.pipeline.embedPendingContext(ctx, Options{Force: true, VectorIndex: true}, log)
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
	if n := servingVector(t, f.idx, freshVector, total); n != total {
		t.Fatalf("graph serves the new vector for %d of %d chunks, want all %d: the rebuild was cut short by the interrupt", n, total, total)
	}
}

// TestEmbedPending_ForceBatchInterruptDuringPublish pins the batch branch,
// which persists the whole set in one pass and owes the same publish: an
// interrupt landing as its rebuild starts must not leave the saved vectors
// unpublished.
func TestEmbedPending_ForceBatchInterruptDuringPublish(t *testing.T) {
	const total = 31
	db := newPipelineStore(t)
	addPendingChunks(t, db, total-1)
	batch := &scriptedBatchEmbedder{vec: staleVector}
	p, idx := batchTestPipeline(t, db, batch)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	log := &cancelOnPublishLogger{cancel: cancel}
	if err := p.embedPendingContext(ctx, Options{Batch: true, VectorIndex: true}, log); err != nil {
		t.Fatalf("baseline pass: %v", err)
	}

	batch.vec = freshVector
	log.armed = true
	err := p.embedPendingContext(ctx, Options{Batch: true, VectorIndex: true, Force: true}, log)
	if !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatalf("the interrupt never reached the context (pass err: %v)", err)
	}
	if err != nil {
		t.Fatalf("forced batch pass = %v, want the publish to finish after the interrupt", err)
	}
	if n := servingVector(t, idx, freshVector, total); n != total {
		t.Fatalf("graph serves the new vector for %d of %d chunks, want all %d: the rebuild was cut short by the interrupt", n, total, total)
	}
}

// TestEmbedPending_ForceDeferredNothingSavedSkipsPublish pins the other side
// of the publish guard: a deferred pass that fails before saving anything
// has nothing the graph is owed, so it reports the failure without a
// pass-final rebuild or a publish line.
func TestEmbedPending_ForceDeferredNothingSavedSkipsPublish(t *testing.T) {
	provider := &interruptingDocEmbedder{vec: staleVector, failOnCall: 1}
	p, _, _ := pendingPassPipeline(t, 31, provider)
	var log captureLogger
	err := p.embedPendingContext(context.Background(), Options{Force: true, VectorIndex: true}, &log)
	if err == nil || !strings.Contains(err.Error(), "provider down") {
		t.Fatalf("forced pass = %v, want the provider failure", err)
	}
	if out := log.buf.String(); strings.Contains(out, "Syncing vector index") || strings.Contains(out, "publishing the") {
		t.Fatalf("nothing was saved, but the pass announced a publish: %q", out)
	}
}

// TestEmbedPending_ForceDeferredFailureJoinsPublishError: when the publish
// itself fails after the pass stopped early, both causes come back — the
// provider failure and the rebuild failure.
func TestEmbedPending_ForceDeferredFailureJoinsPublishError(t *testing.T) {
	const (
		total = 31
		batch = 25 // the provider fails on the second realtime batch
	)
	provider := &interruptingDocEmbedder{vec: staleVector, failOnCall: 2}
	p, db, _ := pendingPassPipeline(t, total, provider)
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
	// A vector outside the index dimension makes the pass-final rebuild fail,
	// but only once it reads every persisted embedding. It sits on a chunk
	// the failing batch never reaches, so the forced pass cannot repair it.
	chunks, err := db.GetChunksWithoutEmbeddingPageContext(context.Background(), 0, "", 0, total, true)
	if err != nil || len(chunks) != total {
		t.Fatalf("pending chunks: %v (%d)", err, len(chunks))
	}
	if err := db.PersistChunkEmbeddingContext(context.Background(), chunks[total-1].ID, []float32{1, 2, 3}); err != nil {
		t.Fatalf("poison a vector: %v", err)
	}

	var log captureLogger
	err = p.embedPendingContext(context.Background(), Options{Force: true, VectorIndex: true}, &log)
	if err == nil || !strings.Contains(err.Error(), "provider down") || !strings.Contains(err.Error(), "vector index sync") {
		t.Fatalf("forced pass = %v, want the provider failure and the publish failure joined", err)
	}
	if !strings.Contains(log.buf.String(), fmt.Sprintf("publishing the %d chunk(s) saved before the failure", batch)) {
		t.Fatalf("log does not report the deferred publish: %q", log.buf.String())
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
			got, detached := publishContext(ctx, embeddingSink{deferred: tt.deferred}, tt.saved)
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
