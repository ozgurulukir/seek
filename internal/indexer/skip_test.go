package indexer

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/ozgurulukir/seek/internal/store"
	"github.com/ozgurulukir/seek/internal/store/storetest"
)

// testRun builds a bare background-context run for tests that call the
// per-operation helpers directly. The logger is inherited from the instance
// so tests that install a capture logger still see the lines.
func testRun(idx *Indexer) *syncRun {
	return idx.newRun(context.Background(), nil)
}

func skipTestIndexer(t *testing.T) (*Indexer, *store.Store, *store.Collection) {
	t.Helper()
	tmp := t.TempDir()
	db, err := store.Open(filepath.Join(tmp, "test.db"))
	if err != nil {
		storetest.SkipIfFTS5Disabled(t, err)
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	col, err := db.CreateCollection("skip", store.CollectionTypeDocuments, tmp, "")
	if err != nil {
		t.Fatal(err)
	}
	idx := New(cfgFromTest(t, tmp, filepath.Join(tmp, "test.db")), db)
	idx.WithLogger(nopLogger{})
	return idx, db, col
}

func TestSkipUnchangedMissingDocument(t *testing.T) {
	idx, _, col := skipTestIndexer(t)
	existing, unchanged, err := idx.skipUnchanged(testRun(idx), col, "doc.md", "hash1", 100)
	if err != nil {
		t.Fatalf("missing document must not error: %v", err)
	}
	if unchanged {
		t.Error("missing document must be re-indexed")
	}
	if existing != nil {
		t.Errorf("missing document must return a nil document, got %+v", existing)
	}
}

func TestSkipUnchangedHashMismatch(t *testing.T) {
	idx, db, col := skipTestIndexer(t)
	docID, err := db.UpsertDocument(col.ID, "doc.md", "t", "hash1", 100, 1)
	if err != nil {
		t.Fatal(err)
	}
	existing, unchanged, err := idx.skipUnchanged(testRun(idx), col, "doc.md", "hash2", 100)
	if err != nil {
		t.Fatalf("hash mismatch must not error: %v", err)
	}
	if unchanged {
		t.Error("changed content must be re-indexed")
	}
	// The loaded document is returned so the caller never re-fetches the row.
	if existing == nil || existing.ID != docID || existing.ContentHash != "hash1" {
		t.Errorf("existing = %+v, want the stored row %d with hash1", existing, docID)
	}
}

func TestSkipUnchangedRefreshesMtime(t *testing.T) {
	idx, db, col := skipTestIndexer(t)
	docID, err := db.UpsertDocument(col.ID, "doc.md", "t", "hash1", 100, 1)
	if err != nil {
		t.Fatal(err)
	}
	existing, unchanged, err := idx.skipUnchanged(testRun(idx), col, "doc.md", "hash1", 200)
	if err != nil {
		t.Fatalf("unchanged document must not error: %v", err)
	}
	if !unchanged {
		t.Fatal("unchanged document must be skipped")
	}
	if existing == nil || existing.ID != docID {
		t.Errorf("existing = %+v, want the stored row %d", existing, docID)
	}
	doc, err := db.GetDocumentByIDContext(context.Background(), docID)
	if err != nil {
		t.Fatal(err)
	}
	if doc.Mtime != 200 {
		t.Errorf("mtime not refreshed: got %v, want 200", doc.Mtime)
	}
}
