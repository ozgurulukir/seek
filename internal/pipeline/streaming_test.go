package pipeline

import (
	"context"
	"fmt"
	"testing"

	"github.com/ozgurulukir/seek/internal/embed"
)

// countingEmbedder records how many text items crossed the embedder across
// all calls, so page boundaries are observable.
type countingEmbedder struct {
	mockDocEmbedder
	items int
}

func (c *countingEmbedder) EmbedDocumentsContext(ctx context.Context, texts []string) ([][]float32, error) {
	c.items += len(texts)
	return c.mockDocEmbedder.EmbedDocumentsContext(ctx, texts)
}

// TestStreamPendingChunks_PagesAcrossKeyset pins the audit-P1 behavior: the
// realtime pass processes the pending set in keyset pages instead of
// materializing every pending chunk with full content. A tiny page size
// forces four pages over a ten-chunk backlog; every chunk must still be
// embedded exactly once and nothing stays pending afterwards.
func TestStreamPendingChunks_PagesAcrossKeyset(t *testing.T) {
	db := newPipelineStore(t)
	col, err := db.GetCollectionByName("notes")
	if err != nil {
		t.Fatalf("get collection: %v", err)
	}
	for i := 0; i < 9; i++ {
		docID, err := db.UpsertDocument(col.ID, fmt.Sprintf("n%d.md", i), "Note", fmt.Sprintf("h%d", i), 1.0, 1)
		if err != nil {
			t.Fatalf("upsert doc %d: %v", i, err)
		}
		if err := db.InsertChunk(docID, 0, "hello world content", nil); err != nil {
			t.Fatalf("insert chunk %d: %v", i, err)
		}
	}

	mock := &countingEmbedder{mockDocEmbedder: mockDocEmbedder{vec: []float32{0.1, 0.2}}}
	p := New(appConfigFor(t, nil), db, nil, embed.Provider{Document: mock})
	p.pageSize = 3 // 10 pending chunks -> pages of 3+3+3+1

	var log captureLogger
	saved, err := p.streamPendingChunks(context.Background(), Options{}, &log, 10, 0, newEmbeddingSink(db, Options{}))
	if err != nil {
		t.Fatalf("streamPendingChunks: %v", err)
	}
	if saved != 10 {
		t.Errorf("saved = %d, want 10", saved)
	}
	if mock.items != 10 {
		t.Errorf("expected 10 chunks embedded across pages, got %d", mock.items)
	}
	if mock.calls != 4 {
		t.Errorf("expected 4 embedder calls (one per page), got %d", mock.calls)
	}
	remaining, err := db.GetChunksWithoutEmbeddingContext(context.Background(), false)
	if err != nil {
		t.Fatalf("fetch remaining: %v", err)
	}
	if len(remaining) != 0 {
		t.Errorf("expected no pending chunks after the streaming pass, got %d", len(remaining))
	}
}

// TestStreamPendingChunks_ExactPageMultiple pins the keyset termination on
// an exact page multiple. When the pending set divides evenly by the page
// size, no page is short, so the loop must end on the empty fetch that
// follows the last full page — the short-page break never fires. Nine
// pending chunks at page size three mean three full pages and one empty
// fetch; every chunk must still be embedded exactly once.
func TestStreamPendingChunks_ExactPageMultiple(t *testing.T) {
	db := newPipelineStore(t)
	col, err := db.GetCollectionByName("notes")
	if err != nil {
		t.Fatalf("get collection: %v", err)
	}
	for i := 0; i < 8; i++ {
		docID, err := db.UpsertDocument(col.ID, fmt.Sprintf("n%d.md", i), "Note", fmt.Sprintf("h%d", i), 1.0, 1)
		if err != nil {
			t.Fatalf("upsert doc %d: %v", i, err)
		}
		if err := db.InsertChunk(docID, 0, "hello world content", nil); err != nil {
			t.Fatalf("insert chunk %d: %v", i, err)
		}
	}

	mock := &countingEmbedder{mockDocEmbedder: mockDocEmbedder{vec: []float32{0.1, 0.2}}}
	p := New(appConfigFor(t, nil), db, nil, embed.Provider{Document: mock})
	p.pageSize = 3 // 9 pending chunks -> three full pages of 3, then an empty fetch

	var log captureLogger
	saved, err := p.streamPendingChunks(context.Background(), Options{}, &log, 9, 0, newEmbeddingSink(db, Options{}))
	if err != nil {
		t.Fatalf("streamPendingChunks: %v", err)
	}
	if saved != 9 {
		t.Errorf("saved = %d, want 9", saved)
	}
	if mock.items != 9 {
		t.Errorf("expected 9 chunks embedded across pages, got %d", mock.items)
	}
	if mock.calls != 3 {
		t.Errorf("expected 3 embedder calls (one per full page), got %d", mock.calls)
	}
	remaining, err := db.GetChunksWithoutEmbeddingContext(context.Background(), false)
	if err != nil {
		t.Fatalf("fetch remaining: %v", err)
	}
	if len(remaining) != 0 {
		t.Errorf("expected no pending chunks after the streaming pass, got %d", len(remaining))
	}
}
