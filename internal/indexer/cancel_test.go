package indexer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ozgurulukir/seek/internal/extractor"
	"github.com/ozgurulukir/seek/internal/source"
	"github.com/ozgurulukir/seek/internal/store"
	"github.com/ozgurulukir/seek/internal/store/storetest"
)

// cancelExtractor cancels the run context on Extract and reports the
// context error, simulating a cancellation landing mid-operation.
type cancelExtractor struct {
	cancel context.CancelFunc
}

func (e cancelExtractor) Extract(ctx context.Context, _ string) (extractor.Result, error) {
	e.cancel()
	return extractor.Result{}, ctx.Err()
}

func (e cancelExtractor) Supports(string) bool { return true }
func (e cancelExtractor) Name() string         { return "cancel" }

func assertNoFailureKind(t *testing.T, report SyncReport, kind string) {
	t.Helper()
	for _, e := range report.Errors {
		if e.Kind == kind {
			t.Errorf("report.Errors contains a spurious %q failure for %q: %q", kind, e.Path, e.Error)
		}
	}
}

// TestMarkdownCancelDuringUpsertOnLastFileReturnsContextError pins that a
// cancellation landing during the last file's upsert aborts the pass with
// the context error instead of recording a spurious persistence failure
// and returning nil.
func TestMarkdownCancelDuringUpsertOnLastFileReturnsContextError(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "only.md"), []byte("# T\n\nbody\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "test.db")
	db, err := store.Open(dbPath)
	if err != nil {
		storetest.SkipIfFTS5Disabled(t, err)
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	col, err := db.CreateCollection("notes", store.CollectionTypeMarkdown, root, "*.md")
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fake := &fakeIndexWriter{
		upsertAndReplaceFunc: func(ctx context.Context, _ store.DocumentIndex) (int64, error) {
			cancel()
			return 0, ctx.Err()
		},
	}
	idx := NewWithDependencies(cfgFromTest(t, tmp, dbPath), db, nil, fake)
	idx.WithLogger(nopLogger{})

	report, err := idx.SyncCollectionWithReport(ctx, col, nopLogger{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	// The collection-level failure is still counted (Failed > 0 keeps
	// cmd/sync outcome detection working); only the spurious per-file
	// persistence entry is gone.
	if report.Failed != 1 {
		t.Errorf("report.Failed = %d, want 1 (collection-kind cancellation entry)", report.Failed)
	}
	assertNoFailureKind(t, report, "persistence")
}

// TestDocumentsCancelDuringExtractReturnsContextError pins the same
// cancellation propagation for the documents handler, whose per-file
// helper reports outcomes through a status enum.
func TestDocumentsCancelDuringExtractReturnsContextError(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "only.txt"), []byte("body\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "test.db")
	db, err := store.Open(dbPath)
	if err != nil {
		storetest.SkipIfFTS5Disabled(t, err)
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	col, err := db.CreateCollection("docs", store.CollectionTypeDocuments, root, "")
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	idx := NewWithDependencies(cfgFromTest(t, tmp, dbPath), db,
		overrideResolverOf(cancelExtractor{cancel: cancel}), db)
	idx.WithLogger(nopLogger{})

	report, err := idx.SyncCollectionWithReport(ctx, col, nopLogger{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if report.Failed != 1 {
		t.Errorf("report.Failed = %d, want 1 (collection-kind cancellation entry)", report.Failed)
	}
	assertNoFailureKind(t, report, "extraction")
}

// TestConversationCancelDuringParseReturnsContextError pins cancellation
// propagation for the shared conversation loop: a parse cancelled on the
// last file must not be recorded as a scan failure.
func TestConversationCancelDuringParseReturnsContextError(t *testing.T) {
	idx, _, col := cleanupTestIndexer(t)

	path := filepath.Join(t.TempDir(), "session.jsonl")
	if err := os.WriteFile(path, []byte("alpha question\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	run := idx.newRun(ctx, nopLogger{})
	err := idx.syncConversation(run, col,
		func() ([]source.ConversationFile, []source.ScanIssue, error) {
			return []source.ConversationFile{{Path: path, Mtime: 100, ContentHash: "hash-v1"}}, nil, nil
		},
		func(string, int) (ConversationBatch, error) {
			cancel()
			return ConversationBatch{}, ctx.Err()
		}, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	assertNoFailureKind(t, run.report, "scan")
}

// TestSyncMarkdownCleanupErrorWording pins the markdown-specific cleanup
// error noun: orphan-cleanup failures in the markdown handler read
// "cleanup markdown documents", distinct from the documents handler.
func TestSyncMarkdownCleanupErrorWording(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.md"), []byte("# T\n\nbody\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "test.db")
	db, err := store.Open(dbPath)
	if err != nil {
		storetest.SkipIfFTS5Disabled(t, err)
		t.Fatal(err)
	}
	col, err := db.CreateCollection("notes", store.CollectionTypeMarkdown, root, "*.md")
	if err != nil {
		t.Fatal(err)
	}
	idx := New(cfgFromTest(t, tmp, dbPath), db)
	idx.WithLogger(nopLogger{})
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	_, err = idx.SyncCollectionWithReport(context.Background(), col, nopLogger{})
	if err == nil || !strings.Contains(err.Error(), "cleanup markdown documents:") {
		t.Fatalf("err = %v, want it to contain %q", err, "cleanup markdown documents:")
	}
}
