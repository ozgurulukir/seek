package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/ozgurulukir/seek/internal/store/storetest"
)

func newTestStore(t testing.TB) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		storetest.SkipIfFTS5Disabled(t, err)
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func insertVecDoc(t *testing.T, s *Store, title string, embs [][]float32) {
	t.Helper()
	col, err := s.CreateCollection("col-"+title, "markdown", "/tmp", "**/*.md")
	if err != nil {
		t.Fatalf("CreateCollection: %v", err)
	}
	docID, err := s.UpsertDocument(col.ID, "/tmp/"+title+".md", title, "hash", 1, 1)
	if err != nil {
		t.Fatalf("UpsertDocument: %v", err)
	}
	for i, e := range embs {
		if err := s.InsertChunk(docID, i, title+" chunk", e); err != nil {
			t.Fatalf("InsertChunk: %v", err)
		}
	}
}

func TestGetChunksWithoutEmbeddingForCollectionType(t *testing.T) {
	s := newTestStore(t)
	claude, err := s.CreateCollection("claude", CollectionTypeClaude, "/tmp", "")
	if err != nil {
		t.Fatalf("CreateCollection claude: %v", err)
	}
	codex, err := s.CreateCollection("codex", CollectionTypeCodex, "/tmp", "")
	if err != nil {
		t.Fatalf("CreateCollection codex: %v", err)
	}
	claudeDoc, err := s.UpsertDocument(claude.ID, "/tmp/claude.jsonl", "Claude", "claude", 1, 1)
	if err != nil {
		t.Fatalf("UpsertDocument claude: %v", err)
	}
	codexDoc, err := s.UpsertDocument(codex.ID, "/tmp/codex.jsonl", "Codex", "codex", 1, 1)
	if err != nil {
		t.Fatalf("UpsertDocument codex: %v", err)
	}
	if err := s.InsertChunk(claudeDoc, 0, "claude missing", nil); err != nil {
		t.Fatalf("InsertChunk claude missing: %v", err)
	}
	if err := s.InsertChunk(claudeDoc, 1, "claude embedded", []float32{1}); err != nil {
		t.Fatalf("InsertChunk claude embedded: %v", err)
	}
	if err := s.InsertChunk(codexDoc, 0, "codex missing", nil); err != nil {
		t.Fatalf("InsertChunk codex missing: %v", err)
	}

	missing, err := s.GetChunksWithoutEmbeddingForCollectionTypeContext(context.Background(), CollectionTypeClaude, false)
	if err != nil {
		t.Fatalf("GetChunksWithoutEmbeddingForCollectionType missing: %v", err)
	}
	if len(missing) != 1 || missing[0].DocumentID != claudeDoc {
		t.Errorf("missing chunks = %#v, want only Claude missing chunk", missing)
	}
	all, err := s.GetChunksWithoutEmbeddingForCollectionTypeContext(context.Background(), CollectionTypeClaude, true)
	if err != nil {
		t.Fatalf("GetChunksWithoutEmbeddingForCollectionType force: %v", err)
	}
	if len(all) != 2 {
		t.Errorf("force chunks = %d, want 2 Claude chunks", len(all))
	}
}

// cosineSimilarity edge cases must keep returning 0 (not panic / NaN),
// matching prior hand-rolled behavior after switching to vek32.
func TestCosineSimilarityEdgeCases(t *testing.T) {
	if got := cosineSimilarity(nil, nil); got != 0 {
		t.Errorf("nil/nil = %v, want 0", got)
	}
	if got := cosineSimilarity([]float32{1, 2}, []float32{1}); got != 0 {
		t.Errorf("mismatch len = %v, want 0", got)
	}
	if got := cosineSimilarity([]float32{0, 0}, []float32{1, 1}); got != 0 {
		t.Errorf("zero a = %v, want 0", got)
	}
	if got := cosineSimilarity([]float32{1, 1}, []float32{0, 0}); got != 0 {
		t.Errorf("zero b = %v, want 0", got)
	}
	closeEnough := func(a, b float64) bool {
		d := a - b
		if d < 0 {
			d = -d
		}
		return d < 1e-6
	}
	if got := cosineSimilarity([]float32{1, 0}, []float32{1, 0}); !closeEnough(got, 1) {
		t.Errorf("identical = %v, want ~1", got)
	}
	if got := cosineSimilarity([]float32{1, 0}, []float32{0, 1}); !closeEnough(got, 0) {
		t.Errorf("orthogonal = %v, want ~0", got)
	}
}

// SearchVector must return nearest neighbours sorted by similarity, and cap at limit.
func TestSearchVectorOrdersBySimilarity(t *testing.T) {
	s := newTestStore(t)
	// query = [1, 0]; nearest first, farthest last.
	insertVecDoc(t, s, "near", [][]float32{{0.99, 0.1}})
	insertVecDoc(t, s, "far", [][]float32{{0.1, 0.99}})
	insertVecDoc(t, s, "mid", [][]float32{{0.6, 0.8}})

	res, err := s.SearchVectorContext(context.Background(), []float32{1, 0}, 2, nil)
	if err != nil {
		t.Fatalf("SearchVector: %v", err)
	}
	if len(res) != 2 {
		t.Fatalf("len = %d, want 2 (limit)", len(res))
	}
	if res[0].Title != "near" || res[1].Title != "mid" {
		t.Errorf("got order [%s, %s], want [near, mid]", res[0].Title, res[1].Title)
	}
	// Scores must be descending and in (0,1].
	if res[0].Score < res[1].Score {
		t.Errorf("scores not descending: %v > %v", res[0].Score, res[1].Score)
	}
}

// SearchVector returns nothing for an empty embedding table without error.
func TestSearchVectorEmpty(t *testing.T) {
	s := newTestStore(t)
	res, err := s.SearchVectorContext(context.Background(), []float32{1, 0}, 5, nil)
	if err != nil {
		t.Fatalf("SearchVector on empty: %v", err)
	}
	if len(res) != 0 {
		t.Errorf("len = %d, want 0", len(res))
	}
}

var sink float64

func BenchmarkCosineSimilarity(b *testing.B) {
	a := make([]float32, 1024)
	c := make([]float32, 1024)
	for i := range a {
		a[i] = float32(i%7) / 10
		c[i] = float32(i%5) / 10
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		sink = cosineSimilarity(a, c)
	}
	_ = sink
}

func BenchmarkBubbleSort(b *testing.B) {
	// Reconstruct the old O(n^2) bubble sort for a size-N slice of scores.
	mk := func(n int) []struct{ score float64 } {
		s := make([]struct{ score float64 }, n)
		for i := range s {
			s[i].score = float64((i * 7919) % n)
		}
		return s
	}
	b.Run("bubble_2000", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			all := mk(2000)
			for x := 0; x < len(all); x++ {
				for j := x + 1; j < len(all); j++ {
					if all[j].score > all[x].score {
						all[x], all[j] = all[j], all[x]
					}
				}
			}
		}
	})
	b.Run("sortSlice_2000", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			all := mk(2000)
			sort.Slice(all, func(i, j int) bool { return all[i].score > all[j].score })
		}
	})
}

func TestSearchFTS(t *testing.T) {
	store := newTestStore(t)

	col, err := store.CreateCollection("test-col", "markdown", "/tmp", "**/*.md")
	if err != nil {
		t.Fatalf("CreateCollection: %v", err)
	}

	// Insert test documents
	doc1ID, err := store.UpsertDocument(col.ID, "/path/to/doc1", "Doc 1", "hash1", 1, 1)
	if err != nil {
		t.Fatalf("InsertDocument 1: %v", err)
	}
	if err := store.UpsertFTSContext(context.Background(), doc1ID, "Security Vulnerability Fix", "Content describing an SQL injection issue in search logic."); err != nil {
		t.Fatalf("UpsertFTS 1: %v", err)
	}

	doc2ID, err := store.UpsertDocument(col.ID, "/path/to/doc2", "Doc 2", "hash2", 1, 1)
	if err != nil {
		t.Fatalf("InsertDocument 2: %v", err)
	}
	if err := store.UpsertFTSContext(context.Background(), doc2ID, "Performance Update", "Optimizing the indexer performance and chunking speed."); err != nil {
		t.Fatalf("UpsertFTS 2: %v", err)
	}

	// Test regular SearchFTS execution
	results, err := store.SearchFTSContext(context.Background(), "injection", 10, nil)
	if err != nil {
		t.Fatalf("SearchFTS failed: %v", err)
	}

	if len(results) != 1 {
		t.Fatalf("expected 1 result, got %d", len(results))
	}

	if results[0].DocumentID != doc1ID {
		t.Errorf("expected to find doc1 (id %d), got id %d", doc1ID, results[0].DocumentID)
	}
}

func TestStore_AutocompleteTerms(t *testing.T) {
	store := newTestStore(t)

	col, err := store.CreateCollection("test-col", "markdown", "/tmp", "**/*.md")
	if err != nil {
		t.Fatalf("CreateCollection: %v", err)
	}

	docID, err := store.UpsertDocument(col.ID, "/path/to/doc", "Doc", "hash", 1, 1)
	if err != nil {
		t.Fatalf("UpsertDocument: %v", err)
	}
	if err := store.UpsertFTSContext(context.Background(), docID, "Algorithm Testing", "Architecture indexing autocomplete performance"); err != nil {
		t.Fatalf("UpsertFTS: %v", err)
	}

	terms, err := store.AutocompleteTerms("algo", 5)
	if err != nil {
		t.Fatalf("AutocompleteTerms failed: %v", err)
	}
	if len(terms) == 0 || terms[0] != "algorithm" {
		t.Errorf("expected ['algorithm'], got %v", terms)
	}

	termsAuto, err := store.AutocompleteTerms("auto", 5)
	if err != nil {
		t.Fatalf("AutocompleteTerms failed: %v", err)
	}
	if len(termsAuto) == 0 || termsAuto[0] != "autocomplete" {
		t.Errorf("expected ['autocomplete'], got %v", termsAuto)
	}
}

func TestSyncVectorIndexIncremental(t *testing.T) {
	store := newTestStore(t)
	vi := newLinearIndex(2)
	store.SetVectorIndex(vi)

	col, err := store.CreateCollection("vec-col", "markdown", "/tmp", "**/*.md")
	if err != nil {
		t.Fatalf("CreateCollection: %v", err)
	}

	docID, err := store.UpsertDocument(col.ID, "/path/to/doc1", "Doc 1", "hash1", 1, 1)
	if err != nil {
		t.Fatalf("UpsertDocument: %v", err)
	}

	// Insert chunk 1 with embedding
	if err := store.InsertChunk(docID, 0, "chunk 1", []float32{1.0, 0.0}); err != nil {
		t.Fatalf("InsertChunk 1: %v", err)
	}

	// 1. Initial sync (from empty)
	added, err := store.SyncVectorIndexIncremental()
	if err != nil {
		t.Fatalf("initial SyncVectorIndexIncremental: %v", err)
	}
	if vi.Len() != 1 {
		t.Errorf("expected 1 vector in index, got %d", vi.Len())
	}

	// 2. Second sync without new chunks (should add 0)
	added, err = store.SyncVectorIndexIncremental()
	if err != nil {
		t.Fatalf("second SyncVectorIndexIncremental: %v", err)
	}
	if added != 0 {
		t.Errorf("expected 0 new chunks added, got %d", added)
	}
	if vi.Len() != 1 {
		t.Errorf("expected index length 1, got %d", vi.Len())
	}

	// 3. Add second chunk
	if err := store.InsertChunk(docID, 1, "chunk 2", []float32{0.0, 1.0}); err != nil {
		t.Fatalf("InsertChunk 2: %v", err)
	}

	added, err = store.SyncVectorIndexIncremental()
	if err != nil {
		t.Fatalf("third SyncVectorIndexIncremental: %v", err)
	}
	if added != 1 {
		t.Errorf("expected 1 new chunk added, got %d", added)
	}
	if vi.Len() != 2 {
		t.Errorf("expected index length 2, got %d", vi.Len())
	}

	// 4. Delete document (and its chunks) -> the delete path purges the
	// graph entries in the same transaction (audit T6), so the index is
	// immediately consistent; the Len()>dbCount full-rebuild heuristic
	// remains only a safety net.
	if err := store.DeleteDocumentContext(context.Background(), docID); err != nil {
		t.Fatalf("DeleteDocument: %v", err)
	}
	if vi.Len() != 0 {
		t.Errorf("expected index length 0 immediately after delete, got %d", vi.Len())
	}
	_, err = store.SyncVectorIndexIncremental()
	if err != nil {
		t.Fatalf("SyncVectorIndexIncremental after delete: %v", err)
	}
	if vi.Len() != 0 {
		t.Errorf("expected index length 0 after post-delete sync, got %d", vi.Len())
	}
}

func TestUpdateChunkEmbeddingUpdatesVectorIndex(t *testing.T) {
	store := newTestStore(t)
	vi := newLinearIndex(2)
	store.SetVectorIndex(vi)

	col, err := store.CreateCollection("vec-col", "markdown", "/tmp", "**/*.md")
	if err != nil {
		t.Fatalf("CreateCollection: %v", err)
	}
	docID, err := store.UpsertDocument(col.ID, "/path/to/doc", "Doc", "hash", 1, 1)
	if err != nil {
		t.Fatalf("UpsertDocument: %v", err)
	}
	if err := store.InsertChunk(docID, 0, "chunk", []float32{1, 0}); err != nil {
		t.Fatalf("InsertChunk: %v", err)
	}
	if _, err := store.SyncVectorIndexIncremental(); err != nil {
		t.Fatalf("initial sync: %v", err)
	}

	if err := store.PublishChunkEmbeddingsBatchContext(context.Background(), []ChunkEmbeddingUpdate{{ChunkID: 1, Embedding: []float32{0, 1}}}); err != nil {
		t.Fatalf("UpdateChunkEmbedding: %v", err)
	}
	results, err := vi.Search([]float32{0, 1}, 1)
	if err != nil {
		t.Fatalf("vector search: %v", err)
	}
	if len(results) != 1 || results[0].ChunkID != 1 || results[0].Score < 0.99 {
		t.Fatalf("expected updated vector result, got %v", results)
	}
}

func TestUpdateChunkEmbeddingRebuildsHNSWForExistingID(t *testing.T) {
	store := newTestStore(t)
	idx, err := newHNSWIndex(2, 16, 50)
	if err != nil {
		t.Fatal(err)
	}
	store.SetVectorIndex(idx)

	col, err := store.CreateCollection("hnsw-update", CollectionTypeMarkdown, t.TempDir(), "*.md")
	if err != nil {
		t.Fatal(err)
	}
	docID, err := store.UpsertDocument(col.ID, "note.md", "Note", "hash", 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.InsertChunk(docID, 0, "content", []float32{1, 0}); err != nil {
		t.Fatal(err)
	}
	var chunkID int64
	if err := store.db.QueryRow(`SELECT id FROM chunks WHERE document_id = ?`, docID).Scan(&chunkID); err != nil {
		t.Fatal(err)
	}
	if err := store.SyncVectorIndexContext(context.Background()); err != nil {
		t.Fatal(err)
	}

	if err := store.PublishChunkEmbeddingsBatchContext(context.Background(), []ChunkEmbeddingUpdate{{ChunkID: chunkID, Embedding: []float32{0, 1}}}); err != nil {
		t.Fatalf("replace HNSW embedding: %v", err)
	}
	results, err := idx.Search([]float32{0, 1}, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].ChunkID != chunkID || results[0].Score < 0.99 {
		t.Fatalf("updated HNSW results = %v", results)
	}
}

func TestUpdateChunkEmbeddingRestoresSQLiteWhenHNSWRebuildFails(t *testing.T) {
	store := newTestStore(t)
	idx, err := newHNSWIndex(2, 16, 50)
	if err != nil {
		t.Fatal(err)
	}
	store.SetVectorIndex(idx)

	col, err := store.CreateCollection("hnsw-rollback", CollectionTypeMarkdown, t.TempDir(), "*.md")
	if err != nil {
		t.Fatal(err)
	}
	docID, err := store.UpsertDocument(col.ID, "note.md", "Note", "hash", 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.InsertChunk(docID, 0, "valid", []float32{1, 0}); err != nil {
		t.Fatal(err)
	}
	if err := store.InsertChunk(docID, 1, "invalid", []float32{1, 0, 0}); err != nil {
		t.Fatal(err)
	}
	var chunkID int64
	if err := store.db.QueryRow(`SELECT id FROM chunks WHERE document_id = ? AND seq = 0`, docID).Scan(&chunkID); err != nil {
		t.Fatal(err)
	}
	if err := idx.Add(chunkID, []float32{1, 0}); err != nil {
		t.Fatal(err)
	}

	err = store.PublishChunkEmbeddingsBatchContext(context.Background(), []ChunkEmbeddingUpdate{{ChunkID: chunkID, Embedding: []float32{0, 1}}})
	if err == nil || !strings.Contains(err.Error(), "dimension mismatch") {
		t.Fatalf("UpdateChunkEmbedding error = %v, want dimension mismatch", err)
	}
	var blob []byte
	if err := store.db.QueryRow(`SELECT embedding FROM chunks WHERE id = ?`, chunkID).Scan(&blob); err != nil {
		t.Fatal(err)
	}
	got := decodeEmbedding(blob)
	if len(got) != 2 || got[0] != 1 || got[1] != 0 {
		t.Fatalf("restored SQLite embedding = %v, want [1 0]", got)
	}
	results, err := idx.Search([]float32{1, 0}, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].ChunkID != chunkID || results[0].Score < 0.99 {
		t.Fatalf("preserved HNSW results = %v", results)
	}
}

func TestSyncVectorIndexFullPreservesHNSWOnFailure(t *testing.T) {
	store := newTestStore(t)
	idx, err := newHNSWIndex(2, 16, 50)
	if err != nil {
		t.Fatal(err)
	}
	if err := idx.Add(99, []float32{1, 0}); err != nil {
		t.Fatal(err)
	}
	store.SetVectorIndex(idx)

	col, err := store.CreateCollection("mixed", CollectionTypeMarkdown, t.TempDir(), "*.md")
	if err != nil {
		t.Fatal(err)
	}
	docID, err := store.UpsertDocument(col.ID, "mixed.md", "Mixed", "hash", 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.InsertChunk(docID, 0, "wrong dimension", []float32{1, 0, 0}); err != nil {
		t.Fatal(err)
	}

	if err := store.SyncVectorIndexContext(context.Background()); err == nil || !strings.Contains(err.Error(), "dimension mismatch") {
		t.Fatalf("SyncVectorIndex error = %v, want dimension mismatch", err)
	}
	if store.vector() != idx {
		t.Fatal("failed rebuild replaced the active HNSW index")
	}
	if idx.Len() != 1 || !idx.Contains(99) {
		t.Fatalf("original HNSW after failed rebuild: len=%d contains(99)=%v", idx.Len(), idx.Contains(99))
	}
}

func TestFTSRebuildOnTokenizerChange(t *testing.T) {
	store := newTestStore(t)

	col, err := store.CreateCollection("fts-rebuild-col", "markdown", "/tmp", "**/*.md")
	if err != nil {
		t.Fatalf("CreateCollection: %v", err)
	}

	docID, err := store.UpsertDocument(col.ID, "/path/doc.md", "Tokenizer Document", "hash123", 1.0, 5)
	if err != nil {
		t.Fatalf("UpsertDocument: %v", err)
	}

	if err := store.InsertChunk(docID, 0, "rebuilt full text search vocabulary", nil); err != nil {
		t.Fatalf("InsertChunk: %v", err)
	}
	if err := store.UpsertFTSContext(context.Background(), docID, "Tokenizer Document", "rebuilt full text search vocabulary"); err != nil {
		t.Fatalf("UpsertFTS: %v", err)
	}

	// Simulate an older DB version with a different tokenizer (e.g. "unicode61" without diacritics config)
	_, err = store.db.Exec(`DROP TABLE IF EXISTS documents_fts_vocab`)
	if err != nil {
		t.Fatalf("drop vocab: %v", err)
	}
	_, err = store.db.Exec(`DROP TABLE IF EXISTS documents_fts`)
	if err != nil {
		t.Fatalf("drop fts: %v", err)
	}
	oldDDL := `CREATE VIRTUAL TABLE documents_fts USING fts5(title, content, content_rowid='id', tokenize='unicode61')`
	if _, err := store.db.Exec(oldDDL); err != nil {
		t.Fatalf("create old fts: %v", err)
	}

	// Verify ftsNeedsRebuild detects the outdated tokenizer
	needsRebuild, err := store.ftsNeedsRebuild()
	if err != nil {
		t.Fatalf("ftsNeedsRebuild: %v", err)
	}
	if !needsRebuild {
		t.Fatal("expected ftsNeedsRebuild to be true for outdated tokenizer")
	}

	// Trigger migration/initFTS
	if err := store.initFTS(); err != nil {
		t.Fatalf("initFTS migration failed: %v", err)
	}

	// Verify ftsNeedsRebuild is now false
	needsRebuild, err = store.ftsNeedsRebuild()
	if err != nil {
		t.Fatalf("ftsNeedsRebuild after migration: %v", err)
	}
	if needsRebuild {
		t.Fatal("expected ftsNeedsRebuild to be false after migration")
	}

	// Verify SearchFTS works with rebuilt index
	searchResults, err := store.SearchFTSContext(context.Background(), "vocabulary", 5, nil)
	if err != nil {
		t.Fatalf("SearchFTS after rebuild: %v", err)
	}
	if len(searchResults) == 0 {
		t.Fatal("expected search results after rebuild, got none")
	}

	// Verify AutocompleteTerms works with recreated vocab table
	terms, err := store.AutocompleteTerms("vocab", 5)
	if err != nil {
		t.Fatalf("AutocompleteTerms after rebuild: %v", err)
	}
	if len(terms) == 0 || terms[0] != "vocabulary" {
		t.Fatalf("expected autocomplete ['vocabulary'], got %v", terms)
	}
}

func BenchmarkUpdateChunkEmbedding(b *testing.B) {
	s := newTestStore(b)
	col, err := s.CreateCollection("bench-col", "markdown", "/tmp", "**/*.md")
	if err != nil {
		b.Fatal(err)
	}
	docID, err := s.UpsertDocument(col.ID, "/tmp/bench.md", "Bench", "hash", 1, 1)
	if err != nil {
		b.Fatal(err)
	}
	const count = 25
	for i := 0; i < count; i++ {
		if err := s.InsertChunk(docID, i, "chunk content", nil); err != nil {
			b.Fatal(err)
		}
	}
	var ids []int64
	rows, err := s.db.Query("SELECT id FROM chunks WHERE document_id = ? ORDER BY seq ASC", docID)
	if err != nil {
		b.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			b.Fatal(err)
		}
		ids = append(ids, id)
	}
	rows.Close()

	emb := []float32{0.1, 0.2, 0.3, 0.4}

	b.Run("Individual_25", func(b *testing.B) {
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			for _, id := range ids {
				if err := s.PersistChunkEmbeddingContext(context.Background(), id, emb); err != nil {
					b.Fatal(err)
				}
			}
		}
	})

	b.Run("Batch_25", func(b *testing.B) {
		updates := make([]ChunkEmbeddingUpdate, len(ids))
		for i, id := range ids {
			updates[i] = ChunkEmbeddingUpdate{ChunkID: id, Embedding: emb}
		}
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if err := s.PersistChunkEmbeddingsBatchContext(context.Background(), updates); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkUpdateChunkEmbeddingsBatchWithVectorIndex(b *testing.B) {
	s := newTestStore(b)
	vIdx := newLinearIndex(4)
	s.SetVectorIndex(vIdx)

	col, err := s.CreateCollection("bench-vec-col", "markdown", "/tmp", "**/*.md")
	if err != nil {
		b.Fatal(err)
	}
	docID, err := s.UpsertDocument(col.ID, "/tmp/bench-vec.md", "BenchVec", "hash", 1, 1)
	if err != nil {
		b.Fatal(err)
	}

	const count = 100
	emb := []float32{0.1, 0.2, 0.3, 0.4}
	for i := 0; i < count; i++ {
		if err := s.InsertChunk(docID, i, "chunk content", emb); err != nil {
			b.Fatal(err)
		}
	}

	if _, err := s.SyncVectorIndexIncremental(); err != nil {
		b.Fatal(err)
	}

	var ids []int64
	rows, err := s.db.Query("SELECT id FROM chunks WHERE document_id = ? ORDER BY seq ASC", docID)
	if err != nil {
		b.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			b.Fatal(err)
		}
		ids = append(ids, id)
	}
	rows.Close()

	updates := make([]ChunkEmbeddingUpdate, len(ids))
	newEmb := []float32{0.4, 0.3, 0.2, 0.1}
	for i, id := range ids {
		updates[i] = ChunkEmbeddingUpdate{ChunkID: id, Embedding: newEmb}
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := s.PublishChunkEmbeddingsBatchContext(context.Background(), updates); err != nil {
			b.Fatal(err)
		}
	}
}

// TestUpdateChunkEmbeddingsBatchCrossesINGroups proves the previous-embedding
// read (and the restore-on-sync-failure bookkeeping it feeds) works across
// MULTIPLE IN groups of ≤500 ids, including the exact batch-boundary edges
// (500 == one full group, 501 == one full group + one spill id).
func TestUpdateChunkEmbeddingsBatchCrossesINGroups(t *testing.T) {
	for _, tc := range []struct {
		name string
		n    int
	}{
		{"500_exact_single_group", 500},
		{"501_spills_to_second_group", 501},
		{"1001_spills_to_third_group", 1001},
		{"1200_three_groups", 1200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			s.SetVectorIndex(newLinearIndex(4))

			col, err := s.CreateCollection("batching-"+tc.name, CollectionTypeMarkdown, t.TempDir(), "*.md")
			if err != nil {
				t.Fatalf("CreateCollection: %v", err)
			}
			docID, err := s.UpsertDocument(col.ID, "batch.md", "Batch", "hash", 1, 1)
			if err != nil {
				t.Fatalf("UpsertDocument: %v", err)
			}

			emb := []float32{0.1, 0.2, 0.3, 0.4}
			for i := 0; i < tc.n; i++ {
				if err := s.InsertChunk(docID, i, "chunk content", emb); err != nil {
					t.Fatalf("InsertChunk %d: %v", i, err)
				}
			}
			if _, err := s.SyncVectorIndexIncremental(); err != nil {
				t.Fatalf("SyncVectorIndexIncremental: %v", err)
			}

			ids := make([]int64, 0, tc.n)
			rows, err := s.db.Query(`SELECT id FROM chunks WHERE document_id = ? ORDER BY seq ASC`, docID)
			if err != nil {
				t.Fatalf("list chunk ids: %v", err)
			}
			for rows.Next() {
				var id int64
				if err := rows.Scan(&id); err != nil {
					t.Fatalf("scan chunk id: %v", err)
				}
				ids = append(ids, id)
			}
			if err := rows.Err(); err != nil {
				t.Fatalf("rows: %v", err)
			}
			rows.Close()
			if len(ids) != tc.n {
				t.Fatalf("chunked %d ids, want %d", len(ids), tc.n)
			}

			newEmb := []float32{0.4, 0.3, 0.2, 0.1}
			updates := make([]ChunkEmbeddingUpdate, len(ids))
			for i, id := range ids {
				updates[i] = ChunkEmbeddingUpdate{ChunkID: id, Embedding: newEmb}
			}

			groups := (len(ids) + 499) / 500
			if err := s.PublishChunkEmbeddingsBatchContext(context.Background(), updates); err != nil {
				t.Fatalf("PublishChunkEmbeddingsBatchContext (%d ids across %d IN groups): %v", len(ids), groups, err)
			}

			// Every persisted embedding must equal the new vector — including
			// ids served by the second/third IN group, which is exactly where
			// a batch-boundary bug (dropped or misaligned ids) would surface.
			for _, id := range ids {
				var blob []byte
				if err := s.db.QueryRow(`SELECT embedding FROM chunks WHERE id = ?`, id).Scan(&blob); err != nil {
					t.Fatalf("read embedding for chunk %d: %v", id, err)
				}
				got := decodeEmbedding(blob)
				if len(got) != len(newEmb) {
					t.Fatalf("chunk %d: embedding dim %d, want %d", id, len(got), len(newEmb))
				}
				for j := range newEmb {
					if got[j] != newEmb[j] {
						t.Fatalf("chunk %d: embedding[%d] = %v, want %v (id spans IN-group boundary at multiples of 500)", id, j, got[j], newEmb[j])
					}
				}
			}

			// The previous-embedding read must have covered every group, so the
			// live index still knows all ids after the post-update resync.
			if got := s.vector().Len(); got != tc.n {
				t.Fatalf("vector index len = %d, want %d", got, tc.n)
			}
		})
	}
}

func BenchmarkInitCoreSchema(b *testing.B) {
	b.ReportAllocs()
	s := newTestStore(b)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		// Re-run initCoreSchema on the opened store
		if err := s.initCoreSchema(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSyncVectorIndexIncremental(b *testing.B) {
	s := newTestStore(b)
	vIdx := newLinearIndex(4)
	s.SetVectorIndex(vIdx)

	col, err := s.CreateCollection("bench-sync-col", "markdown", "/tmp", "**/*.md")
	if err != nil {
		b.Fatal(err)
	}
	docID, err := s.UpsertDocument(col.ID, "/tmp/bench-sync.md", "BenchSync", "hash", 1, 1)
	if err != nil {
		b.Fatal(err)
	}

	emb := []float32{0.1, 0.2, 0.3, 0.4}
	if err := s.InsertChunk(docID, 99999, "initial chunk", emb); err != nil {
		b.Fatal(err)
	}
	var initialChunkID int64
	if err := s.db.QueryRow("SELECT id FROM chunks WHERE seq = 99999").Scan(&initialChunkID); err != nil {
		b.Fatal(err)
	}

	const count = 1000
	for i := 0; i < count; i++ {
		if err := s.InsertChunk(docID, i, "chunk content", emb); err != nil {
			b.Fatal(err)
		}
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		if err := vIdx.Clear(); err != nil {
			b.Fatal(err)
		}
		if err := vIdx.Add(initialChunkID, emb); err != nil {
			b.Fatal(err)
		}
		b.StartTimer()

		added, err := s.SyncVectorIndexIncremental()
		if err != nil {
			b.Fatal(err)
		}
		if added != count {
			b.Fatalf("added = %d, want %d", added, count)
		}
	}
}

func TestSyncVectorIndexIncremental_BatchBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name string
		n    int
	}{
		{"500_exact_single_group", 500},
		{"501_spills_to_second_group", 501},
		{"1001_spills_to_third_group", 1001},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newTestStore(t)
			vIndex := newLinearIndex(4)
			store.SetVectorIndex(vIndex)

			col, err := store.CreateCollection("vec-col-"+tc.name, "markdown", "/tmp", "**/*.md")
			if err != nil {
				t.Fatalf("CreateCollection: %v", err)
			}
			docID, err := store.UpsertDocument(col.ID, "/path/to/doc", "Doc", "hash", 1, 1)
			if err != nil {
				t.Fatalf("UpsertDocument: %v", err)
			}

			emb := []float32{0.1, 0.2, 0.3, 0.4}
			if err := store.InsertChunk(docID, 99999, "initial chunk", emb); err != nil {
				t.Fatalf("InsertChunk initial: %v", err)
			}
			if _, err := store.SyncVectorIndexIncremental(); err != nil {
				t.Fatalf("initial sync: %v", err)
			}
			if vIndex.Len() != 1 {
				t.Fatalf("initial vector len = %d, want 1", vIndex.Len())
			}

			for i := 0; i < tc.n; i++ {
				if err := store.InsertChunk(docID, i, "batch chunk", emb); err != nil {
					t.Fatalf("InsertChunk %d: %v", i, err)
				}
			}

			added, err := store.SyncVectorIndexIncremental()
			if err != nil {
				t.Fatalf("SyncVectorIndexIncremental: %v", err)
			}
			if added != tc.n {
				t.Fatalf("added = %d, want %d", added, tc.n)
			}
			if vIndex.Len() != tc.n+1 {
				t.Fatalf("vector index len = %d, want %d", vIndex.Len(), tc.n+1)
			}
		})
	}
}

// The HNSW result fetch must batch its IN (...) so a large -l combined with
// filters (searchLimit = limit*10) cannot exceed SQLite's parameter limit.
func TestFetchSearchResultsBatchesLargeIDSet(t *testing.T) {
	s := newTestStore(t)
	col, err := s.CreateCollection("big-fetch", CollectionTypeMarkdown, t.TempDir(), "*.md")
	if err != nil {
		t.Fatal(err)
	}
	docID, err := s.UpsertDocument(col.ID, "note.md", "Note", "hash", 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	const n = 600 // crosses the 500-ID batch boundary
	for i := 0; i < n; i++ {
		if err := s.InsertChunk(docID, i, fmt.Sprintf("chunk %d", i), nil); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := s.db.Query(`SELECT id FROM chunks WHERE document_id = ? ORDER BY seq`, docID)
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	rows.Close()
	if len(ids) != n {
		t.Fatalf("chunk ids = %d, want %d", len(ids), n)
	}

	// Reverse the IDs and attach distinct scores: the output must follow this
	// HNSW order, not rowid order, across both batches.
	results := make([]VectorResult, 0, n)
	for i := n - 1; i >= 0; i-- {
		results = append(results, VectorResult{ChunkID: ids[i], Score: float64(i)})
	}

	got, err := s.fetchSearchResultsContext(context.Background(), results, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != n {
		t.Fatalf("fetch len = %d, want %d", len(got), n)
	}
	for i, r := range got {
		if r.ChunkID != results[i].ChunkID || r.Score != results[i].Score {
			t.Fatalf("result %d = (chunk %d, score %v), want (chunk %d, score %v)",
				i, r.ChunkID, r.Score, results[i].ChunkID, results[i].Score)
		}
	}

	// A filter that matches nothing must be applied to every batch, not just
	// the first one; otherwise the second batch would leak 100 results.
	fs := NewFilterSet()
	fs.Add(&CollectionFilter{Name: "no-such-collection"})
	got, err = s.fetchSearchResultsContext(context.Background(), results, fs)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("filtered fetch len = %d, want 0", len(got))
	}
}

// The linear backend keeps only the top K candidates in a bounded min-heap.
func TestLinearVectorSearchTopKBounded(t *testing.T) {
	s := newTestStore(t)
	embs := [][]float32{
		{1, 0},         // 1.0
		{0.9, 0.43589}, // 0.9
		{0.8, 0.6},     // 0.8
		{0.7, 0.71414}, // 0.7
		{0.6, 0.8},     // 0.6
		{0.5, 0.86603}, // 0.5
		{0.3, 0.95394}, // 0.3
		{0.1, 0.99499}, // 0.1
	}
	for i, e := range embs {
		insertVecDoc(t, s, fmt.Sprintf("v%d", i), [][]float32{e})
	}

	res, err := s.linearSearchVectorContext(context.Background(), []float32{1, 0}, 3, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 3 {
		t.Fatalf("top-3 len = %d, want 3", len(res))
	}
	for i, want := range []string{"v0", "v1", "v2"} {
		if res[i].Title != want {
			t.Errorf("top-3[%d] = %s, want %s", i, res[i].Title, want)
		}
	}
	for i := 1; i < len(res); i++ {
		if res[i-1].Score < res[i].Score {
			t.Fatalf("scores not descending: %v then %v", res[i-1].Score, res[i].Score)
		}
	}

	// limit above the corpus size returns everything; limit <= 0 returns none.
	all, err := s.linearSearchVectorContext(context.Background(), []float32{1, 0}, 20, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != len(embs) {
		t.Errorf("limit 20 len = %d, want %d", len(all), len(embs))
	}
	none, err := s.linearSearchVectorContext(context.Background(), []float32{1, 0}, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(none) != 0 {
		t.Errorf("limit 0 len = %d, want 0", len(none))
	}
}

// closeDBOnFirstAdd forces the vector rebuild to fail while also closing the
// DB, so every restore UPDATE in the rollback loop fails and can be observed.
type closeDBOnFirstAdd struct {
	*linearIndex
	db     *sql.DB
	closed bool
}

func (i *closeDBOnFirstAdd) Add(id int64, v []float32) error {
	if !i.closed {
		i.closed = true
		_ = i.db.Close()
		return errors.New("forced rebuild failure")
	}
	return i.linearIndex.Add(id, v)
}

func TestUpdateChunkEmbeddingsBatchReportsAllRestoreFailures(t *testing.T) {
	s := newTestStore(t)
	base := newLinearIndex(2)
	s.SetVectorIndex(&closeDBOnFirstAdd{linearIndex: base, db: s.db})

	col, err := s.CreateCollection("restore-errors", CollectionTypeMarkdown, t.TempDir(), "*.md")
	if err != nil {
		t.Fatal(err)
	}
	docID, err := s.UpsertDocument(col.ID, "note.md", "Note", "hash", 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	for seq, v := range [][]float32{{1, 0}, {0, 1}} {
		if err := s.InsertChunk(docID, seq, "content", v); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := s.db.Query(`SELECT id FROM chunks WHERE document_id = ? ORDER BY seq`, docID)
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	rows.Close()
	if len(ids) != 2 {
		t.Fatalf("chunk ids = %v, want 2", ids)
	}
	for _, id := range ids {
		if err := base.Add(id, []float32{1, 0}); err != nil {
			t.Fatal(err)
		}
	}

	updates := []ChunkEmbeddingUpdate{
		{ChunkID: ids[0], Embedding: []float32{0, 1}},
		{ChunkID: ids[1], Embedding: []float32{0, 1}},
	}
	err = s.PublishChunkEmbeddingsBatchContext(context.Background(), updates)
	if err == nil {
		t.Fatal("expected a restore failure error")
	}
	msg := err.Error()
	if !strings.Contains(msg, "restore previous embeddings") {
		t.Fatalf("error %q does not report restore failures", msg)
	}
	for _, id := range ids {
		if !strings.Contains(msg, fmt.Sprintf("chunk %d", id)) {
			t.Fatalf("error %q does not report restore failure for chunk %d", msg, id)
		}
	}
}

func assertDocAndFTSTitle(t *testing.T, s *Store, docID int64, want string) {
	t.Helper()
	var docTitle, ftsTitle string
	if err := s.db.QueryRow(`SELECT title FROM documents WHERE id = ?`, docID).Scan(&docTitle); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow(`SELECT title FROM documents_fts WHERE rowid = ?`, docID).Scan(&ftsTitle); err != nil {
		t.Fatal(err)
	}
	if docTitle != want || ftsTitle != want {
		t.Fatalf("documents.title=%q documents_fts.title=%q, want both %q", docTitle, ftsTitle, want)
	}
}

func TestAppendEmptyTitlePreservesDocumentAndFTSTitle(t *testing.T) {
	s := newTestStore(t)
	col, err := s.CreateCollection("titles", CollectionTypeMarkdown, t.TempDir(), "*.md")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	req := DocumentIndex{
		CollectionID: col.ID,
		Path:         "note.md",
		Title:        "Original Title",
		ContentHash:  "hash",
		Mtime:        1,
		LineCount:    1,
		FTSContent:   "first",
		Chunks:       []IndexChunk{{Seq: 0, Content: "first", ChunkType: ChunkTypeText}},
	}
	docID, err := s.UpsertAndReplaceIndex(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	assertDocAndFTSTitle(t, s, docID, "Original Title")

	// An append with an empty title must preserve both titles.
	appendReq := req
	appendReq.Title = ""
	appendReq.FTSContent = "second"
	appendReq.Chunks = []IndexChunk{{Seq: 1, Content: "second", ChunkType: ChunkTypeText}}
	if _, err := s.UpsertAndAppendIndex(ctx, appendReq); err != nil {
		t.Fatal(err)
	}
	assertDocAndFTSTitle(t, s, docID, "Original Title")

	// A non-empty title on an append still updates both titles.
	appendReq.Title = "Renamed"
	if _, err := s.UpsertAndAppendIndex(ctx, appendReq); err != nil {
		t.Fatal(err)
	}
	assertDocAndFTSTitle(t, s, docID, "Renamed")

	// A genuinely empty title on a NEW document stays empty in both tables.
	newReq := req
	newReq.Path = "untitled.md"
	newReq.Title = ""
	newID, err := s.UpsertAndReplaceIndex(ctx, newReq)
	if err != nil {
		t.Fatal(err)
	}
	assertDocAndFTSTitle(t, s, newID, "")
}

// TestReplaceEmptyTitleClearsDocumentAndFTSTitle pins the replace path: an
// empty title must clear both tables. Title preservation is append-only.
func TestReplaceEmptyTitleClearsDocumentAndFTSTitle(t *testing.T) {
	s := newTestStore(t)
	col, err := s.CreateCollection("titles-replace", CollectionTypeMarkdown, t.TempDir(), "*.md")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	req := DocumentIndex{
		CollectionID: col.ID,
		Path:         "note.md",
		Title:        "Original Title",
		ContentHash:  "hash",
		Mtime:        1,
		LineCount:    1,
		FTSContent:   "first",
		Chunks:       []IndexChunk{{Seq: 0, Content: "first", ChunkType: ChunkTypeText}},
	}
	docID, err := s.UpsertAndReplaceIndex(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	assertDocAndFTSTitle(t, s, docID, "Original Title")

	req.Title = ""
	req.FTSContent = "replaced"
	req.Chunks = []IndexChunk{{Seq: 0, Content: "replaced", ChunkType: ChunkTypeText}}
	if _, err := s.UpsertAndReplaceIndex(ctx, req); err != nil {
		t.Fatal(err)
	}
	assertDocAndFTSTitle(t, s, docID, "")
}

// TestAppendFastFieldsReplacesStoredFieldSet pins that a caller-supplied
// computed field set on an append replaces the stored set, so fields the new
// pass no longer produces do not linger as stale metadata.
func TestAppendFastFieldsReplacesStoredFieldSet(t *testing.T) {
	s := newTestStore(t)
	col, err := s.CreateCollection("append-fields", CollectionTypeMarkdown, t.TempDir(), "*.md")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	req := DocumentIndex{
		CollectionID: col.ID,
		Path:         "note.md",
		Title:        "Note",
		ContentHash:  "hash",
		Mtime:        1,
		LineCount:    1,
		FTSContent:   "first",
		Chunks:       []IndexChunk{{Seq: 0, Content: "first", ChunkType: ChunkTypeText}},
		FastFields:   map[string]string{"tags": "old", "entities": "stale"},
	}
	docID, err := s.UpsertAndReplaceIndex(ctx, req)
	if err != nil {
		t.Fatal(err)
	}

	appendReq := req
	appendReq.FTSContent = "second"
	appendReq.Chunks = []IndexChunk{{Seq: 1, Content: "second", ChunkType: ChunkTypeText}}
	appendReq.FastFields = map[string]string{"tags": "new"}
	if _, err := s.UpsertAndAppendIndex(ctx, appendReq); err != nil {
		t.Fatal(err)
	}
	if v, err := s.FastFields().Get(docID, "tags"); err != nil || v != "new" {
		t.Fatalf("tags = %v (%v), want new", v, err)
	}
	if v, err := s.FastFields().Get(docID, "entities"); err != nil || v != nil {
		t.Fatalf("entities = %v (%v), want cleared", v, err)
	}

	// A nil field set on an append keeps what is stored (transient outage).
	appendReq.FastFields = nil
	appendReq.FTSContent = "third"
	appendReq.Chunks = []IndexChunk{{Seq: 2, Content: "third", ChunkType: ChunkTypeText}}
	if _, err := s.UpsertAndAppendIndex(ctx, appendReq); err != nil {
		t.Fatal(err)
	}
	if v, err := s.FastFields().Get(docID, "tags"); err != nil || v != "new" {
		t.Fatalf("tags = %v (%v), want new after nil append", v, err)
	}
}

// TestPublishChunkEmbeddingsAddsFreshIDsToHNSW pins the eager-add branch on
// a real HNSW index: fresh IDs (not yet in the graph) are added
// incrementally and immediately searchable, without a full rebuild.
func TestPublishChunkEmbeddingsAddsFreshIDsToHNSW(t *testing.T) {
	store := newTestStore(t)
	idx, err := newHNSWIndex(2, 16, 50)
	if err != nil {
		t.Fatal(err)
	}
	store.SetVectorIndex(idx)

	col, err := store.CreateCollection("hnsw-add", CollectionTypeMarkdown, t.TempDir(), "*.md")
	if err != nil {
		t.Fatal(err)
	}
	docID, err := store.UpsertDocument(col.ID, "note.md", "Note", "h1", 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.InsertChunk(docID, 0, "fresh", nil); err != nil {
		t.Fatal(err)
	}
	var chunkID int64
	if err := store.db.QueryRow(`SELECT id FROM chunks WHERE document_id = ?`, docID).Scan(&chunkID); err != nil {
		t.Fatal(err)
	}

	// The chunk is persisted first and published second, like a pass that
	// embeds a batch and hands it to the store.
	if err := store.PersistChunkEmbeddingContext(context.Background(), chunkID, []float32{1, 0}); err != nil {
		t.Fatalf("persist: %v", err)
	}
	if idx.Contains(chunkID) {
		t.Fatal("fresh id must not be in the graph before publish")
	}
	if err := store.PublishChunkEmbeddingsBatchContext(context.Background(), []ChunkEmbeddingUpdate{{ChunkID: chunkID, Embedding: []float32{1, 0}}}); err != nil {
		t.Fatalf("publish: %v", err)
	}
	if !idx.Contains(chunkID) {
		t.Fatalf("fresh id %d missing from the graph after publish", chunkID)
	}
	results, err := idx.Search([]float32{1, 0}, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].ChunkID != chunkID || results[0].Score < 0.99 {
		t.Fatalf("search = %v, want chunk %d at ~1.0", results, chunkID)
	}
}

// TestPublishChunkEmbeddingsMixedReplaceAndAdd pins the mixed batch: IDs the
// graph already holds force the atomic full rebuild, which must also pick up
// the fresh IDs in the same batch (they are not added by the skipped
// incremental loop once a rebuild ran).
func TestPublishChunkEmbeddingsMixedReplaceAndAdd(t *testing.T) {
	store := newTestStore(t)
	idx, err := newHNSWIndex(2, 16, 50)
	if err != nil {
		t.Fatal(err)
	}
	store.SetVectorIndex(idx)

	col, err := store.CreateCollection("hnsw-mixed", CollectionTypeMarkdown, t.TempDir(), "*.md")
	if err != nil {
		t.Fatal(err)
	}
	docID, err := store.UpsertDocument(col.ID, "note.md", "Note", "h1", 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.InsertChunk(docID, 0, "replaced", []float32{1, 0}); err != nil {
		t.Fatal(err)
	}
	if err := store.InsertChunk(docID, 1, "fresh", nil); err != nil {
		t.Fatal(err)
	}
	if err := store.SyncVectorIndexContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	var replacedID, freshID int64
	if err := store.db.QueryRow(`SELECT id FROM chunks WHERE document_id = ? AND seq = 0`, docID).Scan(&replacedID); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRow(`SELECT id FROM chunks WHERE document_id = ? AND seq = 1`, docID).Scan(&freshID); err != nil {
		t.Fatal(err)
	}
	if !idx.Contains(replacedID) || idx.Contains(freshID) {
		t.Fatalf("setup: replaced %v fresh %v", idx.Contains(replacedID), idx.Contains(freshID))
	}

	// One batch carrying a replacement (triggers the full rebuild) and a
	// fresh ID (persisted first, so the rebuild must find it in SQLite).
	if err := store.PublishChunkEmbeddingsBatchContext(context.Background(), []ChunkEmbeddingUpdate{
		{ChunkID: replacedID, Embedding: []float32{0, 1}},
		{ChunkID: freshID, Embedding: []float32{0.5, 0.5}},
	}); err != nil {
		t.Fatalf("publish: %v", err)
	}
	if !idx.Contains(freshID) {
		t.Fatalf("fresh id %d missing from the graph after a mixed publish", freshID)
	}
	for _, tc := range []struct {
		id int64
		q  []float32
	}{
		{replacedID, []float32{0, 1}},
		{freshID, []float32{0.5, 0.5}},
	} {
		results, err := idx.Search(tc.q, 1)
		if err != nil {
			t.Fatal(err)
		}
		if len(results) != 1 || results[0].ChunkID != tc.id || results[0].Score < 0.99 {
			t.Fatalf("search %v = %v, want chunk %d at ~1.0", tc.q, results, tc.id)
		}
	}
}
