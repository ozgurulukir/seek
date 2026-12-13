package store

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ozgurulukir/seek/internal/config"
)

func TestNewVectorIndex(t *testing.T) {
	cases := []struct {
		name      string
		cfg       func(cacheDir string) *config.AppConfig
		wantType  string
		expectErr bool
	}{
		{
			name: "default_fallback_to_hnsw",
			cfg: func(cacheDir string) *config.AppConfig {
				return &config.AppConfig{
					Config: config.Config{
						Embedding: config.EmbeddingConfig{Dimensions: 0},
						VectorIndex: config.VectorIndexConfig{
							Backend: "",
							HNSW:    config.HNSWConfig{PersistPath: ""},
						},
					},
					CacheDir: cacheDir,
				}
			},
			wantType: "*store.hnswIndex",
		},
		{
			name: "explicit_hnsw",
			cfg: func(cacheDir string) *config.AppConfig {
				return &config.AppConfig{
					Config: config.Config{
						Embedding: config.EmbeddingConfig{Dimensions: 512},
						VectorIndex: config.VectorIndexConfig{
							Backend: "hnsw",
							HNSW:    config.HNSWConfig{M: 16, EFSearch: 50, PersistPath: filepath.Join(cacheDir, "test.index")},
						},
					},
					CacheDir: cacheDir,
				}
			},
			wantType: "*store.hnswIndex",
		},
		{
			name: "explicit_linear",
			cfg: func(cacheDir string) *config.AppConfig {
				return &config.AppConfig{
					Config: config.Config{
						Embedding: config.EmbeddingConfig{Dimensions: 128},
						VectorIndex: config.VectorIndexConfig{
							Backend: "linear",
						},
					},
					CacheDir: cacheDir,
				}
			},
			wantType: "*store.linearIndex",
		},
		{
			name: "unknown_backend_returns_error",
			cfg: func(cacheDir string) *config.AppConfig {
				return &config.AppConfig{
					Config: config.Config{
						Embedding: config.EmbeddingConfig{Dimensions: 128},
						VectorIndex: config.VectorIndexConfig{
							Backend: "unknown-thing",
						},
					},
					CacheDir: cacheDir,
				}
			},
			expectErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.cfg(t.TempDir())
			idx, err := NewVectorIndex(cfg)

			if (err != nil) != tc.expectErr {
				t.Fatalf("expected error: %v, got: %v", tc.expectErr, err)
			}

			if err == nil {
				gotType := ""
				switch idx.(type) {
				case *hnswIndex:
					gotType = "*store.hnswIndex"
				case *linearIndex:
					gotType = "*store.linearIndex"
				default:
					t.Fatalf("unexpected vector index type returned")
				}

				if gotType != tc.wantType {
					t.Errorf("NewVectorIndex returned %s, want %s", gotType, tc.wantType)
				}
			}
		})
	}
}

// TestNewVectorIndex_HNSWCorruption verifies that a corrupted index file causes NewVectorIndex
// to ignore the corrupt file and return a fresh HNSW index instead of returning an error.
func TestNewVectorIndex_HNSWCorruption(t *testing.T) {
	cacheDir := t.TempDir()
	indexPath := filepath.Join(cacheDir, "corrupt.index")

	if err := os.WriteFile(indexPath, []byte("this is not a valid hnsw index format"), 0644); err != nil {
		t.Fatalf("setup failed: %v", err)
	}

	cfg := &config.AppConfig{
		Config: config.Config{
			Embedding: config.EmbeddingConfig{Dimensions: 128},
			VectorIndex: config.VectorIndexConfig{
				Backend: "hnsw",
				HNSW:    config.HNSWConfig{M: 16, EFSearch: 50, PersistPath: indexPath},
			},
		},
		CacheDir: cacheDir,
	}

	idx, err := NewVectorIndex(cfg)
	if err != nil {
		t.Fatalf("expected NewVectorIndex to recover from corrupt index, got error: %v", err)
	}

	if idx.Len() != 0 {
		t.Errorf("expected empty fresh index, got length %d", idx.Len())
	}
}

func TestStoreCloseFlushesPersistentHNSW(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "test.db")
	indexPath := filepath.Join(t.TempDir(), "vectors.hnsw")
	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	idx, err := newHNSWIndex(3, 16, 50)
	if err != nil {
		t.Fatalf("newHNSWIndex: %v", err)
	}
	idx.persistPath = indexPath
	if err := idx.Add(42, []float32{0.1, 0.2, 0.3}); err != nil {
		t.Fatalf("Add: %v", err)
	}
	s.SetVectorIndex(idx)

	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(indexPath); err != nil {
		t.Fatalf("expected flushed HNSW graph: %v", err)
	}
	if _, err := os.Stat(indexPath + ".meta.json"); err != nil {
		t.Fatalf("expected flushed HNSW manifest: %v", err)
	}

	loaded, err := newHNSWIndex(3, 16, 50)
	if err != nil {
		t.Fatalf("reload flushed HNSW: %v", err)
	}
	if err := loaded.Load(indexPath); err != nil {
		t.Fatalf("load flushed HNSW: %v", err)
	}
	if loaded.Len() != 1 || !loaded.Contains(42) {
		t.Fatalf("reloaded HNSW = len %d, contains(42)=%v; want one persisted vector", loaded.Len(), loaded.Contains(42))
	}

	// Close is a public lifecycle boundary and must be safe to call again.
	if err := s.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestStoreRecoverVectorIndexOnGenerationMismatch(t *testing.T) {
	s := newTestStore(t)
	col, err := s.CreateCollection("notes", CollectionTypeMarkdown, t.TempDir(), "*.md")
	if err != nil {
		t.Fatalf("CreateCollection: %v", err)
	}
	docID, err := s.UpsertDocument(col.ID, "note.md", "Note", "hash", 1, 1)
	if err != nil {
		t.Fatalf("UpsertDocument: %v", err)
	}
	if err := s.InsertChunk(docID, 0, "content", []float32{1, 0, 0}); err != nil {
		t.Fatalf("InsertChunk: %v", err)
	}
	var chunkID int64
	if err := s.db.QueryRow(`SELECT id FROM chunks WHERE document_id = ?`, docID).Scan(&chunkID); err != nil {
		t.Fatalf("read chunk id: %v", err)
	}

	idx, err := newHNSWIndex(3, 16, 50)
	if err != nil {
		t.Fatal(err)
	}
	if err := idx.Add(chunkID, []float32{1, 0, 0}); err != nil {
		t.Fatal(err)
	}
	idx.generation = "old-generation"
	idx.persistPath = filepath.Join(t.TempDir(), "vectors.hnsw")
	if err := idx.Save(idx.persistPath); err != nil {
		t.Fatalf("save stale index: %v", err)
	}
	if err := s.PublishChunkEmbeddingsBatchContext(context.Background(), []ChunkEmbeddingUpdate{{ChunkID: chunkID, Embedding: []float32{0, 1, 0}}}); err != nil {
		t.Fatalf("UpdateChunkEmbedding: %v", err)
	}
	s.SetVectorIndex(idx)

	if err := s.RecoverVectorIndex(context.Background()); err != nil {
		t.Fatalf("RecoverVectorIndex: %v", err)
	}
	if !idx.Contains(chunkID) || idx.Warning() == "" {
		t.Fatalf("recovered index contains=%v warning=%q, want rebuilt graph and warning", idx.Contains(chunkID), idx.Warning())
	}
}

func TestStoreRecoverVectorIndexFromMissingOrCorruptPersistence(t *testing.T) {
	for _, corrupt := range []bool{false, true} {
		t.Run(map[bool]string{false: "missing", true: "corrupt"}[corrupt], func(t *testing.T) {
			s := newTestStore(t)
			col, err := s.CreateCollection("notes", CollectionTypeMarkdown, t.TempDir(), "*.md")
			if err != nil {
				t.Fatalf("CreateCollection: %v", err)
			}
			docID, err := s.UpsertDocument(col.ID, "note.md", "Note", "hash", 1, 1)
			if err != nil {
				t.Fatalf("UpsertDocument: %v", err)
			}
			if err := s.InsertChunk(docID, 0, "content", []float32{1, 0}); err != nil {
				t.Fatalf("InsertChunk: %v", err)
			}
			var chunkID int64
			if err := s.db.QueryRow(`SELECT id FROM chunks WHERE document_id = ?`, docID).Scan(&chunkID); err != nil {
				t.Fatalf("read chunk id: %v", err)
			}

			path := filepath.Join(t.TempDir(), "vectors.hnsw")
			if corrupt {
				if err := os.WriteFile(path, []byte("corrupt"), 0600); err != nil {
					t.Fatalf("write corrupt graph: %v", err)
				}
			}
			cfg := &config.AppConfig{
				Config: config.Config{
					Embedding:   config.EmbeddingConfig{Dimensions: 2},
					VectorIndex: config.VectorIndexConfig{Backend: "hnsw", HNSW: config.HNSWConfig{PersistPath: path}},
				},
				CacheDir: t.TempDir(),
			}
			idx, err := NewVectorIndex(cfg)
			if err != nil {
				t.Fatalf("NewVectorIndex: %v", err)
			}
			s.SetVectorIndex(idx)
			if err := s.RecoverVectorIndex(context.Background()); err != nil {
				t.Fatalf("RecoverVectorIndex: %v", err)
			}
			hnsw, ok := idx.(*hnswIndex)
			if !ok || !hnsw.Contains(chunkID) {
				t.Fatalf("recovered index = %T, contains(%d)=%v; want persisted embedding", idx, chunkID, ok && hnsw.Contains(chunkID))
			}
			if hnsw.NeedsRebuild() {
				t.Fatal("recovery flag remained set after rebuild")
			}
			if hnsw.Warning() == "" {
				t.Fatal("expected recovery warning for untrusted persisted graph")
			}
		})
	}
}

func TestStoreCloseReturnsVectorFlushError(t *testing.T) {
	s := newTestStore(t)
	idx, err := newHNSWIndex(3, 16, 50)
	if err != nil {
		t.Fatal(err)
	}
	idx.persistPath = filepath.Join(t.TempDir(), "missing", "vectors.hnsw")
	if err := idx.Add(1, []float32{1, 0, 0}); err != nil {
		t.Fatal(err)
	}
	s.SetVectorIndex(idx)

	if err := s.Close(); err == nil {
		t.Fatal("Close returned nil after vector flush failure")
	}
	if err := s.Close(); err == nil {
		t.Fatal("second Close returned nil after the original flush failure")
	}
	if err := s.db.Ping(); err == nil {
		t.Fatal("database remained open after Close returned a flush error")
	}
}

func TestHNSWIndex_Add(t *testing.T) {
	idx, err := newHNSWIndex(3, 16, 50)
	if err != nil {
		t.Fatalf("failed to create hnsw index: %v", err)
	}

	err = idx.Add(1, []float32{0.1, 0.2, 0.3})
	if err != nil {
		t.Errorf("expected no error, got %v", err)
	}

	if idx.Len() != 1 {
		t.Errorf("expected length 1, got %d", idx.Len())
	}

	if !idx.dirty {
		t.Errorf("expected dirty flag to be true")
	}

	err = idx.Add(2, []float32{0.1, 0.2})
	if err == nil {
		t.Errorf("expected error for dimension mismatch, got nil")
	}
}

func TestHNSWIndexAddRejectsExistingIDWithoutPanic(t *testing.T) {
	idx, err := newHNSWIndex(3, 16, 50)
	if err != nil {
		t.Fatal(err)
	}
	if err := idx.Add(1, []float32{1, 0, 0}); err != nil {
		t.Fatal(err)
	}
	if err := idx.Add(1, []float32{0, 1, 0}); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("duplicate Add error = %v, want already exists", err)
	}
	if idx.Len() != 1 {
		t.Fatalf("length after rejected duplicate = %d, want 1", idx.Len())
	}
	got, ok := idx.graph.Lookup(1)
	if !ok || len(got) != 3 || got[0] != 1 || got[1] != 0 || got[2] != 0 {
		t.Fatalf("original vector = %v, found=%v", got, ok)
	}
}

func TestHNSWIndexSaveLoadRoundTripWithManifest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vectors.hnsw")
	idx, err := newHNSWIndex(3, 16, 50)
	if err != nil {
		t.Fatal(err)
	}
	if err := idx.Add(7, []float32{1, 0, 0}); err != nil {
		t.Fatal(err)
	}
	if err := idx.Save(path); err != nil {
		t.Fatalf("save: %v", err)
	}
	if _, err := os.Stat(path + ".meta.json"); err != nil {
		t.Fatalf("manifest missing: %v", err)
	}

	loaded, err := newHNSWIndex(3, 16, 50)
	if err != nil {
		t.Fatal(err)
	}
	if err := loaded.Load(path); err != nil {
		t.Fatalf("load: %v", err)
	}
	if loaded.Len() != 1 || !loaded.Contains(7) {
		t.Fatalf("loaded index = len %d, contains(7)=%v", loaded.Len(), loaded.Contains(7))
	}
}

func TestHNSWIndexRejectsManifestDimensionMismatch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vectors.hnsw")
	idx, err := newHNSWIndex(3, 16, 50)
	if err != nil {
		t.Fatal(err)
	}
	if err := idx.Add(1, []float32{1, 0, 0}); err != nil {
		t.Fatal(err)
	}
	if err := idx.Save(path); err != nil {
		t.Fatal(err)
	}
	wrong, err := newHNSWIndex(4, 16, 50)
	if err != nil {
		t.Fatal(err)
	}
	if err := wrong.Load(path); err == nil || !strings.Contains(err.Error(), "manifest mismatch") {
		t.Fatalf("load error = %v, want manifest mismatch", err)
	}
}

// TestHNSWIndexRejectsV2Manifest pins the explicit v2->v3 upgrade path: a
// pre-provenance (v2) manifest is rejected at load even when every other
// field matches, forcing the one-time rebuild that re-proves generation.
func TestHNSWIndexRejectsV2Manifest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vectors.hnsw")
	idx, err := newHNSWIndex(3, 16, 50)
	if err != nil {
		t.Fatal(err)
	}
	if err := idx.Add(1, []float32{1, 0, 0}); err != nil {
		t.Fatal(err)
	}
	if err := idx.Save(path); err != nil {
		t.Fatal(err)
	}
	metaPath := path + ".meta.json"
	raw, err := os.ReadFile(metaPath)
	if err != nil {
		t.Fatal(err)
	}
	var manifest vectorManifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatal(err)
	}
	if manifest.Version != 3 {
		t.Fatalf("saved manifest version = %d, want 3", manifest.Version)
	}
	manifest.Version = 2
	raw, err = json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(metaPath, raw, 0600); err != nil {
		t.Fatal(err)
	}
	fresh, err := newHNSWIndex(3, 16, 50)
	if err != nil {
		t.Fatal(err)
	}
	err = fresh.Load(path)
	if err == nil || !strings.Contains(err.Error(), "manifest mismatch") || !strings.Contains(err.Error(), "version=2") {
		t.Fatalf("load error = %v, want manifest mismatch naming version=2", err)
	}
}

func TestLinearIndex_Add(t *testing.T) {
	idx := newLinearIndex(3)

	err := idx.Add(1, []float32{0.1, 0.2, 0.3})
	if err != nil {
		t.Errorf("expected no error, got %v", err)
	}

	if idx.Len() != 1 {
		t.Errorf("expected length 1, got %d", idx.Len())
	}

	err = idx.Add(2, []float32{0.1, 0.2})
	if err == nil {
		t.Errorf("expected error for dimension mismatch, got nil")
	}
}

func TestHNSWIndex_Search(t *testing.T) {
	dim := 3
	idx, err := newHNSWIndex(dim, 16, 50)
	if err != nil {
		t.Fatalf("failed to create index: %v", err)
	}

	query := []float32{1.0, 0.0, 0.0}
	results, err := idx.Search(query, 2)
	if err != nil {
		t.Fatalf("unexpected error searching empty index: %v", err)
	}
	if len(results) != 0 {
		t.Errorf("expected 0 results, got %d", len(results))
	}

	err = idx.Add(1, []float32{1.0, 0.0, 0.0})
	if err != nil {
		t.Fatalf("failed to add vector 1: %v", err)
	}
	err = idx.Add(2, []float32{0.0, 1.0, 0.0})
	if err != nil {
		t.Fatalf("failed to add vector 2: %v", err)
	}
	err = idx.Add(3, []float32{0.0, 0.0, 1.0})
	if err != nil {
		t.Fatalf("failed to add vector 3: %v", err)
	}

	results, err = idx.Search(query, 2)
	if err != nil {
		t.Fatalf("search failed: %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("expected 2 results, got %d", len(results))
	}
	if results[0].ChunkID != 1 {
		t.Errorf("expected best match to be chunk 1, got %d", results[0].ChunkID)
	}
	if results[0].Score <= 0.99 {
		t.Errorf("expected score close to 1.0 for exact match, got %f", results[0].Score)
	}

	_, err = idx.Search([]float32{1.0, 0.0}, 2)
	if err == nil {
		t.Error("expected error for dimension mismatch, got nil")
	}

	results, err = idx.Search([]float32{1.0, 0.0, 0.0}, 10)
	if err != nil {
		t.Fatalf("search failed: %v", err)
	}
	if len(results) > 3 {
		t.Errorf("expected at most 3 results, got %d", len(results))
	}
}

// --- Generation provenance (#251) ---
// The manifest generation must describe the DB state the graph was built
// from: captured by the sync that built it, invalidated by any mutation
// the graph has not been reconciled with, and never recomputed at flush.

func generationTestIndex(t *testing.T, s *Store) *hnswIndex {
	t.Helper()
	idx, err := newHNSWIndex(3, 16, 50)
	if err != nil {
		t.Fatal(err)
	}
	idx.persistPath = filepath.Join(t.TempDir(), "vectors.hnsw")
	s.SetVectorIndex(idx)
	return idx
}

func chunkIDs(t *testing.T, s *Store) []int64 {
	t.Helper()
	rows, err := s.db.Query(`SELECT id FROM chunks ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return ids
}

func TestFullSyncStampsGenerationWithoutFlush(t *testing.T) {
	s := newTestStore(t)
	insertVecDoc(t, s, "doc", [][]float32{{1, 0, 0}, {0, 1, 0}})
	idx := generationTestIndex(t, s)

	if _, err := s.syncVectorIndexFullContext(context.Background()); err != nil {
		t.Fatalf("full sync: %v", err)
	}
	current, err := s.vectorGenerationContext(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := idx.ManifestGeneration(); got != current {
		t.Errorf("generation after full sync = %q, want DB generation %q", got, current)
	}
}

func TestPersistInvalidatesGenerationAndFlushDoesNotCertify(t *testing.T) {
	s := newTestStore(t)
	insertVecDoc(t, s, "doc", [][]float32{{1, 0, 0}})
	idx := generationTestIndex(t, s)
	ctx := context.Background()
	if _, err := s.syncVectorIndexFullContext(ctx); err != nil {
		t.Fatalf("full sync: %v", err)
	}
	proven := idx.ManifestGeneration()
	if proven == "" {
		t.Fatal("full sync must prove generation")
	}
	chunkID := chunkIDs(t, s)[0]

	// Deferred-style persist: DB moves on, graph does not.
	if err := s.PersistChunkEmbeddingsBatchContext(ctx, []ChunkEmbeddingUpdate{{ChunkID: chunkID, Embedding: []float32{0, 1, 0}}}); err != nil {
		t.Fatalf("persist: %v", err)
	}
	if got := idx.ManifestGeneration(); got != "" {
		t.Fatalf("generation after unreconciled persist = %q, want unproven", got)
	}

	// Flush must stamp the unproven generation, not recompute from SQLite
	// (the pre-#251 bug certified the stale graph as current here).
	if err := s.FlushVectorIndex(ctx); err != nil {
		t.Fatalf("flush: %v", err)
	}
	reloaded, err := newHNSWIndex(3, 16, 50)
	if err != nil {
		t.Fatal(err)
	}
	if err := reloaded.Load(idx.persistPath); err != nil {
		t.Fatalf("reload: %v", err)
	}
	if got := reloaded.ManifestGeneration(); got == proven {
		t.Errorf("flushed manifest generation = proven %q; stale graph was certified", got)
	}

	// Recovery on the reloaded index must rebuild and serve the NEW vector.
	s.SetVectorIndex(reloaded)
	if err := s.RecoverVectorIndex(ctx); err != nil {
		t.Fatalf("recover: %v", err)
	}
	results, err := reloaded.Search([]float32{0, 1, 0}, 1)
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(results) != 1 || results[0].Score < 0.99 {
		t.Errorf("recovered graph does not serve new vector: %+v", results)
	}
	current, err := s.vectorGenerationContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := reloaded.ManifestGeneration(); got != current {
		t.Errorf("generation after recovery = %q, want %q", got, current)
	}
}

func TestIncrementalSyncReestablishesGeneration(t *testing.T) {
	s := newTestStore(t)
	insertVecDoc(t, s, "doc", [][]float32{{1, 0, 0}})
	idx := generationTestIndex(t, s)
	ctx := context.Background()
	if _, err := s.syncVectorIndexFullContext(ctx); err != nil {
		t.Fatalf("full sync: %v", err)
	}
	if idx.ManifestGeneration() == "" {
		t.Fatal("precondition: generation proven after full sync")
	}

	insertVecDoc(t, s, "doc2", [][]float32{{0, 1, 0}})
	// InsertChunk with an embedding invalidates; incremental adds the
	// missing id and re-establishes provenance.
	if _, err := s.SyncVectorIndexIncrementalContext(ctx); err != nil {
		t.Fatalf("incremental sync: %v", err)
	}
	current, err := s.vectorGenerationContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := idx.ManifestGeneration(); got != current {
		t.Errorf("generation after incremental = %q, want %q", got, current)
	}
	if idx.Len() != 2 {
		t.Errorf("graph len = %d, want 2", idx.Len())
	}
}

func TestAddAndClearInvalidateGeneration(t *testing.T) {
	s := newTestStore(t)
	insertVecDoc(t, s, "doc", [][]float32{{1, 0, 0}})
	idx := generationTestIndex(t, s)
	ctx := context.Background()
	if _, err := s.syncVectorIndexFullContext(ctx); err != nil {
		t.Fatalf("full sync: %v", err)
	}
	if idx.ManifestGeneration() == "" {
		t.Fatal("precondition: generation proven")
	}
	if err := idx.Add(9999, []float32{0, 0, 1}); err != nil {
		t.Fatalf("add: %v", err)
	}
	if got := idx.ManifestGeneration(); got != "" {
		t.Errorf("generation after bare Add = %q, want unproven", got)
	}
	if _, err := s.syncVectorIndexFullContext(ctx); err != nil {
		t.Fatalf("full sync again: %v", err)
	}
	if err := idx.Clear(); err != nil {
		t.Fatalf("clear: %v", err)
	}
	if got := idx.ManifestGeneration(); got != "" {
		t.Errorf("generation after Clear = %q, want unproven", got)
	}
}

func TestCancelledFullSyncLeavesGenerationAndGraph(t *testing.T) {
	s := newTestStore(t)
	insertVecDoc(t, s, "doc", [][]float32{{1, 0, 0}})
	idx := generationTestIndex(t, s)
	ctx := context.Background()
	if _, err := s.syncVectorIndexFullContext(ctx); err != nil {
		t.Fatalf("full sync: %v", err)
	}
	insertVecDoc(t, s, "doc2", [][]float32{{0, 1, 0}})
	// InsertChunk already invalidated provenance; the cancelled sync must
	// leave generation and graph exactly as they were (candidate discarded,
	// never published).
	before := idx.ManifestGeneration()
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.syncVectorIndexFullContext(cancelled); err == nil {
		t.Fatal("cancelled full sync must error")
	}
	if got := idx.ManifestGeneration(); got != before {
		t.Errorf("generation after cancelled sync = %q, want unchanged %q", got, before)
	}
	if idx.Len() != 1 {
		t.Errorf("graph len after cancelled sync = %d, want 1 (candidate discarded)", idx.Len())
	}
}

// cancelAfterCallsContext cancels the parent once Err has been called
// more than limit times, landing the cancellation deterministically
// inside a scan instead of racing a goroutine against it. The counter
// is atomic because database/sql may call Err from its watcher
// goroutine as well as the scan goroutine.
type cancelAfterCallsContext struct {
	context.Context
	cancel context.CancelFunc
	limit  int
	calls  atomic.Int32
}

func (c *cancelAfterCallsContext) Err() error {
	if c.calls.Add(1) > int32(c.limit) {
		c.cancel()
	}
	return c.Context.Err()
}

// TestMidScanCancelledFullSyncLeavesGenerationAndGraph extends the
// pre-cancelled pin: with >500 embedded rows the candidate is partially
// built (adds happened) when cancellation lands, and must still be
// discarded whole — the live graph and its generation are unchanged.
func TestMidScanCancelledFullSyncLeavesGenerationAndGraph(t *testing.T) {
	s := newTestStore(t)
	insertVecDoc(t, s, "doc", [][]float32{{1, 0, 0}})
	idx := generationTestIndex(t, s)
	ctx := context.Background()
	if _, err := s.syncVectorIndexFullContext(ctx); err != nil {
		t.Fatalf("full sync: %v", err)
	}
	if idx.Len() != 1 {
		t.Fatalf("precondition: graph len = %d, want 1", idx.Len())
	}
	embs := make([][]float32, 501)
	for i := range embs {
		embs[i] = []float32{1, 0, 0}
	}
	insertVecDoc(t, s, "big", embs)
	before := idx.ManifestGeneration()

	cancelCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	// The scan checks Err once per batch plus once per Add (500/batch),
	// so a limit of 50 lands well inside the first batch's adds.
	limited := &cancelAfterCallsContext{Context: cancelCtx, cancel: cancel, limit: 50}
	added, err := s.syncVectorIndexFullContext(limited)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("mid-scan cancelled sync err = %v, want context.Canceled", err)
	}
	if added == 0 || added >= 502 {
		t.Errorf("candidate adds before cancel = %d, want a partial build (0 < added < 502)", added)
	}
	if got := idx.ManifestGeneration(); got != before {
		t.Errorf("generation after mid-scan cancel = %q, want unchanged %q", got, before)
	}
	if idx.Len() != 1 {
		t.Errorf("graph len after mid-scan cancel = %d, want 1 (partial candidate discarded)", idx.Len())
	}
}

func TestEmptyDBGenerationIsProvenEmptyHash(t *testing.T) {
	s := newTestStore(t)
	idx := generationTestIndex(t, s)
	ctx := context.Background()
	if _, err := s.syncVectorIndexFullContext(ctx); err != nil {
		t.Fatalf("full sync on empty DB: %v", err)
	}
	if got := idx.ManifestGeneration(); got != emptyVectorGeneration {
		t.Errorf("empty-DB generation = %q, want %q", got, emptyVectorGeneration)
	}
	// Recovery must not loop or warn on proven-empty.
	if err := s.RecoverVectorIndex(ctx); err != nil {
		t.Fatalf("recover: %v", err)
	}
	if w := idx.Warning(); w != "" {
		t.Errorf("proven-empty recovery warned: %q", w)
	}
}

// TestRecoverMaterializeOnlyToleratesDimensionDrift pins the fresh-empty
// recovery path: an index that was never loaded and holds nothing carries
// no provenance claim, so failing to materialize persisted embeddings
// (here: 2-dim vectors in a 3-dim index) warns and leaves the graph empty
// instead of failing the whole open — lexical search must not depend on
// vector materialization, and the profile gate owns the mismatch error.
func TestRecoverMaterializeOnlyToleratesDimensionDrift(t *testing.T) {
	s := newTestStore(t)
	insertVecDoc(t, s, "doc", [][]float32{{0.1, 0.2}}) // 2-dim embeddings
	idx, err := newHNSWIndex(3, 16, 50)                // 3-dim index
	if err != nil {
		t.Fatal(err)
	}
	s.SetVectorIndex(idx)

	if err := s.RecoverVectorIndex(context.Background()); err != nil {
		t.Fatalf("materialize-only recovery must not fail open: %v", err)
	}
	if idx.Len() != 0 {
		t.Errorf("graph len = %d, want 0 (materialization skipped)", idx.Len())
	}
	if w := idx.Warning(); !strings.Contains(w, "left empty") {
		t.Errorf("warning = %q, want the materialization-skipped notice", w)
	}
	if got := idx.ManifestGeneration(); got != "" {
		t.Errorf("generation = %q, want unproven (nothing was built)", got)
	}
}

// TestIncrementalSyncDoesNotCertifyReplacedVector pins the value-drift hole
// in ID-only provenance: a deferred persist that replaces the vector of an
// ID already in the graph leaves Len == dbCount and no missing IDs, so the
// incremental scan must NOT stamp the new DB hash onto the stale graph.
// Only a full sync (which rebuilds values from SQLite) re-proves it.
func TestIncrementalSyncDoesNotCertifyReplacedVector(t *testing.T) {
	s := newTestStore(t)
	insertVecDoc(t, s, "doc", [][]float32{{1, 0, 0}})
	idx := generationTestIndex(t, s)
	ctx := context.Background()
	if _, err := s.syncVectorIndexFullContext(ctx); err != nil {
		t.Fatalf("full sync: %v", err)
	}
	if idx.ManifestGeneration() == "" {
		t.Fatal("precondition: generation proven after full sync")
	}
	chunkID := chunkIDs(t, s)[0]

	if err := s.PersistChunkEmbeddingsBatchContext(ctx, []ChunkEmbeddingUpdate{{ChunkID: chunkID, Embedding: []float32{0, 1, 0}}}); err != nil {
		t.Fatalf("persist replacement: %v", err)
	}
	if _, err := s.SyncVectorIndexIncrementalContext(ctx); err != nil {
		t.Fatalf("incremental sync: %v", err)
	}
	if got := idx.ManifestGeneration(); got != "" {
		t.Fatalf("generation after incremental over replaced vector = %q, want unproven (stale graph must not be certified)", got)
	}

	if _, err := s.syncVectorIndexFullContext(ctx); err != nil {
		t.Fatalf("full sync healing: %v", err)
	}
	current, err := s.vectorGenerationContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := idx.ManifestGeneration(); got != current {
		t.Errorf("generation after full sync = %q, want %q", got, current)
	}
	results, err := idx.Search([]float32{0, 1, 0}, 1)
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(results) != 1 || results[0].Score < 0.99 {
		t.Errorf("graph does not serve replaced vector after full sync: %+v", results)
	}
}

// TestDeleteDocumentInvalidatesGeneration pins purge invalidation: deleting
// a document with embedded chunks removes rows the proven graph still
// describes, so provenance must drop to unproven until a sync reconciles.
func TestDeleteDocumentInvalidatesGeneration(t *testing.T) {
	s := newTestStore(t)
	insertVecDoc(t, s, "doc", [][]float32{{1, 0, 0}})
	idx := generationTestIndex(t, s)
	ctx := context.Background()
	if _, err := s.syncVectorIndexFullContext(ctx); err != nil {
		t.Fatalf("full sync: %v", err)
	}
	if idx.ManifestGeneration() == "" {
		t.Fatal("precondition: generation proven after full sync")
	}
	var docID int64
	if err := s.db.QueryRow(`SELECT document_id FROM chunks LIMIT 1`).Scan(&docID); err != nil {
		t.Fatalf("read doc id: %v", err)
	}
	if err := s.DeleteDocumentContext(ctx, docID); err != nil {
		t.Fatalf("delete document: %v", err)
	}
	if got := idx.ManifestGeneration(); got != "" {
		t.Errorf("generation after embedded delete = %q, want unproven", got)
	}
}

// TestGenerationHashFeedsAgree pins the generation byte stream: the stamp a
// full sync captures while draining must equal the standalone recomputation,
// including for a zero-length embedding blob — the row the drain skips from
// the graph but the generation still hashes. A feed that starts skipping
// empties drifts the two and this fails.
func TestGenerationHashFeedsAgree(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	insertVecDoc(t, s, "doc", [][]float32{{1, 0, 0}, {0, 1, 0}})
	if _, err := s.db.Exec(`UPDATE chunks SET embedding = X'' WHERE seq = 1`); err != nil {
		t.Fatalf("empty one blob: %v", err)
	}
	idx := generationTestIndex(t, s)

	if err := s.SyncVectorIndexContext(context.Background()); err != nil {
		t.Fatalf("full sync: %v", err)
	}
	stamped := idx.ManifestGeneration()
	if stamped == "" {
		t.Fatal("full sync must stamp the drain-fed generation")
	}
	if stamped == emptyVectorGeneration {
		t.Fatal("generation of a non-empty DB must differ from the empty-DB generation")
	}
	recomputed, err := s.vectorGenerationContext(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if stamped != recomputed {
		t.Errorf("drain-fed generation %q != standalone recomputation %q", stamped, recomputed)
	}
}

// TestGenerationReestablishableGuard pins the single-home re-establish
// guard's truth table: only an unstamped, metadata-bearing graph whose
// size exactly covers the DB embedded set and whose values are not stale
// may be restamped from an incremental pass.
func TestGenerationReestablishableGuard(t *testing.T) {
	idx := generationTestIndex(t, newTestStore(t))
	// Fresh HNSW graph: unstamped, empty.
	if !generationReestablishable(idx, 0, false) {
		t.Fatal("unstamped empty graph covering an empty DB must be reestablishable")
	}
	if generationReestablishable(idx, 1, false) {
		t.Fatal("size mismatch must not be reestablishable")
	}
	if generationReestablishable(idx, 0, true) {
		t.Fatal("stale values must not be reestablishable")
	}
	idx.SetManifestGeneration("stamped")
	if generationReestablishable(idx, 0, false) {
		t.Fatal("already-stamped graph must not be reestablishable")
	}
	// A backend without manifest metadata (linear scan) never qualifies.
	if generationReestablishable(newLinearIndex(3), 0, false) {
		t.Fatal("index without metadata must not be reestablishable")
	}
	if generationReestablishable(nil, 0, false) {
		t.Fatal("nil index must not be reestablishable")
	}
}
