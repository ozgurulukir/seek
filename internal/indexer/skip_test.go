package indexer

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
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

// TestSkipUnchangedLoadError pins the failure seam the handlers' policy
// rests on: a non-ErrNoRows load failure surfaces as an error (never as
// "changed" or "unchanged"), so handlers can record it per file.
func TestSkipUnchangedLoadError(t *testing.T) {
	idx, _, col := skipTestIndexer(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	run := idx.newRun(ctx, nil)
	existing, unchanged, err := idx.skipUnchanged(run, col, "doc.md", "hash1", 100)
	if err == nil {
		t.Fatal("cancelled-context load must error")
	}
	if unchanged {
		t.Error("failed load must not report unchanged")
	}
	if existing != nil {
		t.Errorf("failed load must return a nil document, got %+v", existing)
	}
}

// TestMarkdownSkipCheckFailureContinuesAndCounts pins the unified
// skip-check policy: a per-file persistence failure during the skip check
// WARNs, records a SyncReport.Errors entry, counts the file failed, and
// continues with the next file instead of aborting the whole pass (the
// old markdown behavior discarded the report and skipped embedding).
//
// The failure is forced by closing the DB before sync; orphan cleanup —
// which would abort on the closed DB first — is bypassed via a scan
// issue (an unreadable .md file), matching the handler's own guard.
// The unreadable-file trick is POSIX-only (Windows chmod toggles the
// read-only attribute, reads still succeed), so the test skips there;
// the handler path under test is platform-identical.
func TestMarkdownSkipCheckFailureContinuesAndCounts(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("chmod 000 does not block reads on Windows; no scan issue can be forced")
	}
	if os.Geteuid() == 0 {
		t.Skip("chmod 000 does not block root reads")
	}
	root := t.TempDir()
	for _, name := range []string{"a.md", "b.md"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("# T\n\nbody\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	unreadable := filepath.Join(root, "unreadable.md")
	if err := os.WriteFile(unreadable, []byte("# T\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(unreadable, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(unreadable, 0o644) })

	dbPath := filepath.Join(t.TempDir(), "test.db")
	db, err := store.Open(dbPath)
	if err != nil {
		storetest.SkipIfFTS5Disabled(t, err)
		t.Fatal(err)
	}
	col, err := db.CreateCollection("notes", store.CollectionTypeMarkdown, root, "*.md")
	if err != nil {
		t.Fatal(err)
	}
	idx := New(cfgFromTest(t, t.TempDir(), dbPath), db)
	idx.WithLogger(nopLogger{})
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	report, err := idx.SyncCollectionWithReport(context.Background(), col, nopLogger{})
	if err != nil {
		t.Fatalf("skip-check failure must not abort the pass: %v", err)
	}
	// 1 scan failure (unreadable) + 2 skip-check failures (closed DB).
	if report.Failed != 3 {
		t.Errorf("report.Failed = %d, want 3 (1 scan + 2 skip check)", report.Failed)
	}
	// Each failure also WARNs (failFile emits the line and counts it):
	// the skip-check policy promises a visible per-file diagnostic, not a
	// silent count.
	if report.Warnings != 3 {
		t.Errorf("report.Warnings = %d, want 3 (1 scan + 2 skip check WARNs)", report.Warnings)
	}
	var persistence int
	for _, e := range report.Errors {
		if e.Kind == "persistence" {
			persistence++
			if !strings.HasSuffix(e.Path, ".md") {
				t.Errorf("persistence failure path = %q, want the failing file", e.Path)
			}
			if !strings.Contains(e.Error, "load document") {
				t.Errorf("persistence failure error = %q, want the skip-check load error", e.Error)
			}
		}
	}
	if persistence != 2 {
		t.Errorf("persistence failures = %d, want 2 (one per readable file, proving continue)", persistence)
	}
}
