package store

import (
	"context"
	"fmt"
	"testing"
)

// seedPendingChunks builds one markdown collection whose documents each hold
// one pending text chunk, returning the collection id.
func seedPendingChunks(t *testing.T, s *Store, n int) int64 {
	t.Helper()
	col, err := s.CreateCollection("pending-page", CollectionTypeMarkdown, t.TempDir(), "*.md")
	if err != nil {
		t.Fatalf("CreateCollection: %v", err)
	}
	for i := 0; i < n; i++ {
		docID, err := s.UpsertDocument(col.ID, fmt.Sprintf("n%d.md", i), "Note", fmt.Sprintf("h%d", i), 1.0, 1)
		if err != nil {
			t.Fatalf("UpsertDocument %d: %v", i, err)
		}
		if err := s.InsertChunk(docID, 0, fmt.Sprintf("content %d", i), nil); err != nil {
			t.Fatalf("InsertChunk %d: %v", i, err)
		}
	}
	return col.ID
}

func TestGetChunksWithoutEmbeddingPage_KeysetWalk(t *testing.T) {
	s := newTestStore(t)
	seedPendingChunks(t, s, 7)

	ctx := context.Background()
	var seen []int64
	last := int64(0)
	for {
		page, err := s.GetChunksWithoutEmbeddingPageContext(ctx, 0, "", last, 3, false)
		if err != nil {
			t.Fatalf("page after %d: %v", last, err)
		}
		if len(page) > 3 {
			t.Fatalf("page size %d exceeds limit 3", len(page))
		}
		for _, c := range page {
			if c.ID <= last {
				t.Fatalf("keyset violated: chunk %d not greater than cursor %d", c.ID, last)
			}
			seen = append(seen, c.ID)
		}
		if len(page) == 0 {
			break
		}
		last = page[len(page)-1].ID
		if len(page) < 3 {
			break
		}
	}
	if len(seen) != 7 {
		t.Fatalf("expected 7 chunks across pages, got %d", len(seen))
	}
	for i := 1; i < len(seen); i++ {
		if seen[i] <= seen[i-1] {
			t.Fatalf("ids not ascending: %v", seen)
		}
	}
}

func TestCountChunksWithoutEmbedding_MirrorsFetchPredicate(t *testing.T) {
	s := newTestStore(t)
	colID := seedPendingChunks(t, s, 4)

	ctx := context.Background()
	total, images, err := s.CountChunksWithoutEmbeddingContext(ctx, 0, "", false)
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if total != 4 || images != 0 {
		t.Fatalf("expected (4, 0), got (%d, %d)", total, images)
	}

	// Persist one embedding: the pending count must drop, the force count must
	// not, and the page fetch must agree with the count.
	first, err := s.GetChunksWithoutEmbeddingPageContext(ctx, 0, "", 0, 1, false)
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	if len(first) != 1 {
		t.Fatalf("expected 1 chunk in page, got %d", len(first))
	}
	if err := s.PersistChunkEmbeddingsBatchContext(ctx, []ChunkEmbeddingUpdate{{ChunkID: first[0].ID, Embedding: []float32{0.1, 0.2}}}); err != nil {
		t.Fatalf("persist embedding: %v", err)
	}
	total, _, err = s.CountChunksWithoutEmbeddingContext(ctx, 0, "", false)
	if err != nil {
		t.Fatalf("count after persist: %v", err)
	}
	if total != 3 {
		t.Fatalf("expected 3 pending after persist, got %d", total)
	}
	total, _, err = s.CountChunksWithoutEmbeddingContext(ctx, 0, "", true)
	if err != nil {
		t.Fatalf("force count: %v", err)
	}
	if total != 4 {
		t.Fatalf("expected force count 4, got %d", total)
	}

	// Collection scope counts only that collection's chunks.
	total, _, err = s.CountChunksWithoutEmbeddingContext(ctx, colID, "", false)
	if err != nil {
		t.Fatalf("collection-scoped count: %v", err)
	}
	if total != 3 {
		t.Fatalf("expected collection-scoped count 3, got %d", total)
	}
}

// TestPersistChunkEmbeddingsBatchSkipsEmptyEmbeddings pins the empty-update
// guard inside the batch persist: writing an empty blob would make the chunk
// non-NULL-embedding (dropping it from the pending set forever) while the
// vector index never sees it — silent loss. The skipped update must not
// poison the transaction either: the valid update in the same batch commits.
func TestPersistChunkEmbeddingsBatchSkipsEmptyEmbeddings(t *testing.T) {
	s := newTestStore(t)
	seedPendingChunks(t, s, 2)

	ctx := context.Background()
	page, err := s.GetChunksWithoutEmbeddingPageContext(ctx, 0, "", 0, 10, false)
	if err != nil {
		t.Fatalf("pending page: %v", err)
	}
	if len(page) != 2 {
		t.Fatalf("expected 2 pending chunks, got %d", len(page))
	}

	if err := s.PersistChunkEmbeddingsBatchContext(ctx, []ChunkEmbeddingUpdate{
		{ChunkID: page[0].ID, Embedding: []float32{}}, // must be skipped
		{ChunkID: page[1].ID, Embedding: []float32{0.3, 0.4}},
	}); err != nil {
		t.Fatalf("batch persist with an empty embedding: %v", err)
	}

	// Only the valid embedding leaves the pending set; the skipped chunk must
	// still be pending so a later pass can embed it.
	total, _, err := s.CountChunksWithoutEmbeddingContext(ctx, 0, "", false)
	if err != nil {
		t.Fatalf("count after batch: %v", err)
	}
	if total != 1 {
		t.Fatalf("expected 1 pending chunk after batch, got %d", total)
	}
	remaining, err := s.GetChunksWithoutEmbeddingPageContext(ctx, 0, "", 0, 10, false)
	if err != nil {
		t.Fatalf("pending page after batch: %v", err)
	}
	if len(remaining) != 1 || remaining[0].ID != page[0].ID {
		t.Fatalf("remaining pending = %v, want the empty-embedding chunk %d", remaining, page[0].ID)
	}
}

func TestCountChunksWithoutEmbedding_CountsImageChunks(t *testing.T) {
	s := newTestStore(t)
	col, err := s.CreateCollection("img-count", CollectionTypeImages, t.TempDir(), "*.png")
	if err != nil {
		t.Fatalf("CreateCollection: %v", err)
	}
	docID, err := s.UpsertDocument(col.ID, "img.png", "Image", "ih1", 1.0, 1)
	if err != nil {
		t.Fatalf("UpsertDocument: %v", err)
	}
	if err := s.InsertImageChunk(docID, 0, "caption", "img.png", nil); err != nil {
		t.Fatalf("InsertImageChunk: %v", err)
	}
	total, images, err := s.CountChunksWithoutEmbeddingContext(context.Background(), 0, "", false)
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if total != 1 || images != 1 {
		t.Fatalf("expected (1, 1), got (%d, %d)", total, images)
	}
}

// TestCountChunksWithoutEmbedding_TreatsLegacyNullTypeAsText pins the
// equivalence between the count and the fetch for rows written before
// chunk_type existed: both must classify NULL as text, never as image.
func TestCountChunksWithoutEmbedding_TreatsLegacyNullTypeAsText(t *testing.T) {
	s := newTestStore(t)
	seedPendingChunks(t, s, 1)
	if _, err := s.db.Exec(`UPDATE chunks SET chunk_type = NULL`); err != nil {
		t.Fatalf("null out chunk_type: %v", err)
	}
	total, images, err := s.CountChunksWithoutEmbeddingContext(context.Background(), 0, "", false)
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if total != 1 || images != 0 {
		t.Fatalf("legacy row counted as (%d, %d), want (1, 0)", total, images)
	}
	page, err := s.GetChunksWithoutEmbeddingPageContext(context.Background(), 0, "", 0, 5, false)
	if err != nil {
		t.Fatalf("page fetch: %v", err)
	}
	if len(page) != 1 || page[0].ChunkType != ChunkTypeText {
		t.Fatalf("fetch classified legacy row as (%d chunks, type %v), want 1 text chunk", len(page), page[0].ChunkType)
	}
}

func TestGetChunksWithoutEmbeddingPage_RejectsNonPositiveLimit(t *testing.T) {
	s := newTestStore(t)
	seedPendingChunks(t, s, 1)
	if _, err := s.GetChunksWithoutEmbeddingPageContext(context.Background(), 0, "", 0, 0, false); err == nil {
		t.Fatal("expected an error for limit 0, got none")
	}
}
