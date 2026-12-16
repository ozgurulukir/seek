package indexer

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "github.com/mattn/go-sqlite3"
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

// assertNoWarnContaining fails when any captured log line contains substr.
// Warnings unrelated to the cancellation (e.g. the semantic service being
// unreachable) are allowed; the one for the expected cancellation is not.
func assertNoWarnContaining(t *testing.T, capture *warnCapture, substr string) {
	t.Helper()
	capture.mu.Lock()
	defer capture.mu.Unlock()
	for _, msg := range capture.got {
		if strings.Contains(msg, substr) {
			t.Errorf("spurious WARN for an expected cancellation: %q", msg)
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

// cancelAfterWriter succeeds on the first succeed upserts, then cancels
// the context and reports its error, simulating a cancellation landing
// mid-pass after some files already indexed.
func cancelAfterWriter(cancel context.CancelFunc, succeed int) *fakeIndexWriter {
	calls := 0
	return &fakeIndexWriter{
		upsertAndReplaceFunc: func(ctx context.Context, _ store.DocumentIndex) (int64, error) {
			calls++
			if calls > succeed {
				cancel()
				return 0, ctx.Err()
			}
			return int64(calls), nil
		},
	}
}

// okThenCancelExtractor returns result on the first Extract, then cancels
// the context and reports its error on every subsequent call.
type okThenCancelExtractor struct {
	cancel context.CancelFunc
	calls  int
	result extractor.Result
}

func (e *okThenCancelExtractor) Extract(ctx context.Context, _ string) (extractor.Result, error) {
	e.calls++
	if e.calls > 1 {
		e.cancel()
		return extractor.Result{}, ctx.Err()
	}
	return e.result, nil
}

func (e *okThenCancelExtractor) Supports(string) bool { return true }
func (e *okThenCancelExtractor) Name() string         { return "ok-then-cancel" }

func openCancelTestStore(t *testing.T) (*store.Store, string, string) {
	t.Helper()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "test.db")
	db, err := store.Open(dbPath)
	if err != nil {
		storetest.SkipIfFTS5Disabled(t, err)
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db, tmp, dbPath
}

func writeCancelTestFile(t *testing.T, dir, name string, content []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), content, 0o644); err != nil {
		t.Fatal(err)
	}
}

func assertCancelPreservedIndexed(t *testing.T, report SyncReport, err error, wantIndexed int) {
	t.Helper()
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if report.Indexed != wantIndexed {
		t.Errorf("report.Indexed = %d, want %d (counts before cancellation must survive)", report.Indexed, wantIndexed)
	}
	// Handler flushed no failures; SyncCollectionWithReport adds the
	// single collection-level failure for the aborted pass.
	if report.Failed != 1 {
		t.Errorf("report.Failed = %d, want 1 (collection-kind cancellation entry)", report.Failed)
	}
}

// TestMarkdownCancelPreservesIndexedCount pins that a file indexed before
// a cancellation on a later file still counts in the report.
func TestMarkdownCancelPreservesIndexedCount(t *testing.T) {
	root := t.TempDir()
	writeCancelTestFile(t, root, "a.md", []byte("# A\n\nbody a\n"))
	writeCancelTestFile(t, root, "b.md", []byte("# B\n\nbody b\n"))
	db, tmp, dbPath := openCancelTestStore(t)
	col, err := db.CreateCollection("notes", store.CollectionTypeMarkdown, root, "*.md")
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	idx := NewWithDependencies(cfgFromTest(t, tmp, dbPath), db, nil, cancelAfterWriter(cancel, 1))
	idx.WithLogger(nopLogger{})

	report, err := idx.SyncCollectionWithReport(ctx, col, nopLogger{})
	assertCancelPreservedIndexed(t, report, err, 1)
	assertNoFailureKind(t, report, "persistence")
}

// TestMarkdownCancelPreservesSkippedCount pins that an unchanged file
// skipped before a cancellation on a later changed file still counts.
func TestMarkdownCancelPreservesSkippedCount(t *testing.T) {
	root := t.TempDir()
	writeCancelTestFile(t, root, "a.md", []byte("# A\n\nbody a\n"))
	writeCancelTestFile(t, root, "b.md", []byte("# B\n\nbody b\n"))
	db, tmp, dbPath := openCancelTestStore(t)
	col, err := db.CreateCollection("notes", store.CollectionTypeMarkdown, root, "*.md")
	if err != nil {
		t.Fatal(err)
	}

	// Seed the index with the real writer so both files are current.
	seedIdx := New(cfgFromTest(t, tmp, dbPath), db)
	seedIdx.WithLogger(nopLogger{})
	if _, err := seedIdx.SyncCollectionWithReport(context.Background(), col, nopLogger{}); err != nil {
		t.Fatal(err)
	}
	// Change only b.md; a.md (lexically first) is skipped, then the
	// cancelling writer aborts on b.md's upsert.
	writeCancelTestFile(t, root, "b.md", []byte("# B\n\nbody b changed\n"))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	idx := NewWithDependencies(cfgFromTest(t, tmp, dbPath), db, nil, cancelAfterWriter(cancel, 0))
	idx.WithLogger(nopLogger{})

	report, err := idx.SyncCollectionWithReport(ctx, col, nopLogger{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if report.Skipped != 1 {
		t.Errorf("report.Skipped = %d, want 1 (skipped before cancellation must survive)", report.Skipped)
	}
	if report.Indexed != 0 {
		t.Errorf("report.Indexed = %d, want 0", report.Indexed)
	}
	if report.Failed != 1 {
		t.Errorf("report.Failed = %d, want 1 (collection-kind cancellation entry)", report.Failed)
	}
	assertNoFailureKind(t, report, "persistence")
}

// TestDocumentsCancelDuringSemanticStateCountsIndexed pins that a
// cancellation landing after the document upsert committed (inside
// recordSemanticSyncState) neither warns about the expected cancellation
// nor drops the committed document from report.Indexed.
func TestDocumentsCancelDuringSemanticStateCountsIndexed(t *testing.T) {
	root := t.TempDir()
	writeCancelTestFile(t, root, "only.txt", []byte("body\n"))
	db, tmp, dbPath := openCancelTestStore(t)
	col, err := db.CreateCollection("docs", store.CollectionTypeDocuments, root, "")
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := cfgFromTest(t, tmp, dbPath)
	// Semantic enabled makes the handler record state even without fast
	// fields, so the write path runs against the cancelled context.
	cfg.Config.Semantic.Enabled = true
	writer := &fakeIndexWriter{
		upsertAndReplaceFunc: func(context.Context, store.DocumentIndex) (int64, error) {
			cancel() // the document committed, then the run was cancelled
			return 1, nil
		},
	}
	idx := NewWithDependencies(cfg, db, overrideResolverOf(mockExtractor{}), writer)
	idx.WithLogger(nopLogger{})

	capture := &warnCapture{}
	report, err := idx.SyncCollectionWithReport(ctx, col, capture)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if report.Indexed != 1 {
		t.Errorf("report.Indexed = %d, want 1 (committed document must survive cancellation)", report.Indexed)
	}
	assertNoWarnContaining(t, capture, "record semantic state")
	assertNoFailureKind(t, report, "persistence")
}

// TestPDFCancelDuringSemanticStateCountsIndexed pins the same contract for
// the PDF handler's local indexed counter.
func TestPDFCancelDuringSemanticStateCountsIndexed(t *testing.T) {
	root := t.TempDir()
	writeCancelTestFile(t, root, "a.pdf", []byte("not a pdf at all\n"))
	db, tmp, dbPath := openCancelTestStore(t)
	col, err := db.CreateCollection("docs", store.CollectionTypePDF, root, "*.pdf")
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := cfgFromTest(t, tmp, dbPath)
	cfg.Config.Semantic.Enabled = true
	writer := &fakeIndexWriter{
		upsertAndReplaceFunc: func(context.Context, store.DocumentIndex) (int64, error) {
			cancel()
			return 1, nil
		},
	}
	// The cancellation lands in the semantic-state write (fake writer), not
	// in extraction, so a plain extractor is enough here.
	idx := NewWithDependencies(cfg, db, overrideResolverOf(mockExtractor{}), writer)
	idx.WithLogger(nopLogger{})

	capture := &warnCapture{}
	report, err := idx.SyncCollectionWithReport(ctx, col, capture)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if report.Indexed != 1 {
		t.Errorf("report.Indexed = %d, want 1 (committed document must survive cancellation)", report.Indexed)
	}
	assertNoWarnContaining(t, capture, "record semantic state")
	assertNoFailureKind(t, report, "persistence")
}

// TestConversationCancelDuringSemanticStateCountsIndexed pins the same
// contract for the shared conversation loop.
func TestConversationCancelDuringSemanticStateCountsIndexed(t *testing.T) {
	idx, _, col := cleanupTestIndexer(t)
	idx.cfg.Config.Semantic.Enabled = true

	dir := t.TempDir()
	path := filepath.Join(dir, "session.jsonl")
	// CountLinesContext reads the file, so it must exist on disk.
	writeCancelTestFile(t, dir, "session.jsonl", []byte("alpha question\n"))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	capture := &warnCapture{}
	run := idx.newRun(ctx, capture)
	run.writer = &fakeIndexWriter{
		upsertAndReplaceFunc: func(context.Context, store.DocumentIndex) (int64, error) {
			cancel()
			return 1, nil
		},
	}
	err := idx.syncConversation(run, col,
		func() ([]source.ConversationFile, []source.ScanIssue, error) {
			return []source.ConversationFile{{Path: path, Mtime: 100, ContentHash: "hash-v1"}}, nil, nil
		},
		func(string, int) (ConversationBatch, error) {
			return ConversationBatch{Text: "alpha question\n", Title: "Alpha", SessionID: "sess-a"}, nil
		}, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if run.report.Indexed != 1 {
		t.Errorf("run.report.Indexed = %d, want 1 (committed document must survive cancellation)", run.report.Indexed)
	}
	assertNoWarnContaining(t, capture, "record semantic state")
	assertNoFailureKind(t, run.report, "persistence")
}

// TestDocumentsSemanticStateErrorWarnsAndContinues pins the
// non-cancellation branch: a failed semantic-state write for a committed
// document still warns and keeps the pass going, and the document stays
// counted as indexed.
func TestDocumentsSemanticStateErrorWarnsAndContinues(t *testing.T) {
	root := t.TempDir()
	writeCancelTestFile(t, root, "a.txt", []byte("body a\n"))
	writeCancelTestFile(t, root, "b.txt", []byte("body b\n"))
	db, tmp, dbPath := openCancelTestStore(t)
	col, err := db.CreateCollection("docs", store.CollectionTypeDocuments, root, "")
	if err != nil {
		t.Fatal(err)
	}

	cfg := cfgFromTest(t, tmp, dbPath)
	cfg.Config.Semantic.Enabled = true
	// The fake writer reports a docID that was never persisted, so recording
	// the semantic state fails with a real (non-context) error per file.
	writer := &fakeIndexWriter{
		upsertAndReplaceFunc: func(context.Context, store.DocumentIndex) (int64, error) {
			return 1, nil
		},
	}
	idx := NewWithDependencies(cfg, db, overrideResolverOf(mockExtractor{}), writer)
	idx.WithLogger(nopLogger{})

	capture := &warnCapture{}
	report, err := idx.SyncCollectionWithReport(context.Background(), col, capture)
	if err != nil {
		t.Fatalf("err = %v, want nil (semantic-state errors warn and continue)", err)
	}
	if report.Indexed != 2 {
		t.Errorf("report.Indexed = %d, want 2", report.Indexed)
	}
	capture.mu.Lock()
	warns := 0
	for _, msg := range capture.got {
		if strings.Contains(msg, "record semantic state") {
			warns++
		}
	}
	capture.mu.Unlock()
	if warns != 2 {
		t.Errorf("semantic-state WARNs = %d, want 2 (one per committed document)", warns)
	}
}

// TestDocumentsCancelPreservesIndexedCount pins the same preservation for
// the documents handler when extraction cancels on the second file.
func TestDocumentsCancelPreservesIndexedCount(t *testing.T) {
	root := t.TempDir()
	writeCancelTestFile(t, root, "a.txt", []byte("body a\n"))
	writeCancelTestFile(t, root, "b.txt", []byte("body b\n"))
	db, tmp, dbPath := openCancelTestStore(t)
	col, err := db.CreateCollection("docs", store.CollectionTypeDocuments, root, "")
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ext := &okThenCancelExtractor{cancel: cancel, result: extractor.Result{Content: "extracted body\n", Title: "Doc"}}
	idx := NewWithDependencies(cfgFromTest(t, tmp, dbPath), db, overrideResolverOf(ext), db)
	idx.WithLogger(nopLogger{})

	report, err := idx.SyncCollectionWithReport(ctx, col, nopLogger{})
	assertCancelPreservedIndexed(t, report, err, 1)
	assertNoFailureKind(t, report, "extraction")
	assertNoFailureKind(t, report, "persistence")
}

// TestConversationCancelPreservesIndexedCount pins preservation for the
// shared conversation loop when parsing cancels on the second file.
func TestConversationCancelPreservesIndexedCount(t *testing.T) {
	idx, _, col := cleanupTestIndexer(t)

	dir := t.TempDir()
	pathA := filepath.Join(dir, "a.jsonl")
	pathB := filepath.Join(dir, "b.jsonl")
	writeCancelTestFile(t, dir, "a.jsonl", []byte("alpha question\n"))
	writeCancelTestFile(t, dir, "b.jsonl", []byte("beta question\n"))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	run := idx.newRun(ctx, nopLogger{})
	calls := 0
	err := idx.syncConversation(run, col,
		func() ([]source.ConversationFile, []source.ScanIssue, error) {
			return []source.ConversationFile{
				{Path: pathA, Mtime: 100, ContentHash: "hash-a"},
				{Path: pathB, Mtime: 100, ContentHash: "hash-b"},
			}, nil, nil
		},
		func(string, int) (ConversationBatch, error) {
			calls++
			if calls > 1 {
				cancel()
				return ConversationBatch{}, ctx.Err()
			}
			return ConversationBatch{Text: "alpha question\n", Title: "Alpha", SessionID: "sess-a"}, nil
		}, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if run.report.Indexed != 1 {
		t.Errorf("run.report.Indexed = %d, want 1 (indexed before cancellation must survive)", run.report.Indexed)
	}
	if run.report.Failed != 0 {
		t.Errorf("run.report.Failed = %d, want 0 (handler adds no failure for a cancelled file)", run.report.Failed)
	}
	assertNoFailureKind(t, run.report, "scan")
}

// TestCodeCancelPreservesIndexedCount pins preservation for the code handler.
func TestCodeCancelPreservesIndexedCount(t *testing.T) {
	root := t.TempDir()
	writeCancelTestFile(t, root, "a.go", []byte("package main\n\nfunc a() {}\n"))
	writeCancelTestFile(t, root, "b.go", []byte("package main\n\nfunc b() {}\n"))
	db, tmp, dbPath := openCancelTestStore(t)
	col, err := db.CreateCollection("code", store.CollectionTypeCode, root, "*.go")
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	idx := NewWithDependencies(cfgFromTest(t, tmp, dbPath), db, nil, cancelAfterWriter(cancel, 1))
	idx.WithLogger(nopLogger{})

	report, err := idx.SyncCollectionWithReport(ctx, col, nopLogger{})
	assertCancelPreservedIndexed(t, report, err, 1)
	assertNoFailureKind(t, report, "persistence")
}

var cancelTestPNG = []byte{
	0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A, 0x00, 0x00, 0x00, 0x0D,
	0x49, 0x48, 0x44, 0x52, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
	0x08, 0x06, 0x00, 0x00, 0x00, 0x1F, 0x15, 0xC4, 0x89, 0x00, 0x00, 0x00,
	0x0D, 0x49, 0x44, 0x41, 0x54, 0x78, 0x9C, 0x63, 0x00, 0x01, 0x00, 0x00,
	0x05, 0x00, 0x01, 0x0D, 0x0A, 0x2D, 0xB4, 0x00, 0x00, 0x00, 0x00, 0x49,
	0x45, 0x4E, 0x44, 0xAE, 0x42, 0x60, 0x82,
}

// TestImageCancelPreservesIndexedCount pins preservation for the image handler.
func TestImageCancelPreservesIndexedCount(t *testing.T) {
	root := t.TempDir()
	writeCancelTestFile(t, root, "a.png", cancelTestPNG)
	writeCancelTestFile(t, root, "b.png", cancelTestPNG)
	db, tmp, dbPath := openCancelTestStore(t)
	col, err := db.CreateCollection("pics", store.CollectionTypeImages, root, "*.png")
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	idx := NewWithDependencies(cfgFromTest(t, tmp, dbPath), db, nil, cancelAfterWriter(cancel, 1))
	idx.WithLogger(nopLogger{})

	report, err := idx.SyncCollectionWithReport(ctx, col, nopLogger{})
	assertCancelPreservedIndexed(t, report, err, 1)
	assertNoFailureKind(t, report, "persistence")
}

// TestPDFCancelPreservesIndexedCount pins preservation for the PDF handler
// when extraction cancels on the second file.
func TestPDFCancelPreservesIndexedCount(t *testing.T) {
	root := t.TempDir()
	writeCancelTestFile(t, root, "a.pdf", []byte("not a pdf at all\n"))
	writeCancelTestFile(t, root, "b.pdf", []byte("not a pdf at all\n"))
	db, tmp, dbPath := openCancelTestStore(t)
	col, err := db.CreateCollection("docs", store.CollectionTypePDF, root, "*.pdf")
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ext := &okThenCancelExtractor{cancel: cancel, result: extractor.Result{Content: "pdf body\n"}}
	idx := NewWithDependencies(cfgFromTest(t, tmp, dbPath), db, overrideResolverOf(ext), db)
	idx.WithLogger(nopLogger{})

	report, err := idx.SyncCollectionWithReport(ctx, col, nopLogger{})
	assertCancelPreservedIndexed(t, report, err, 1)
	assertNoFailureKind(t, report, "extraction")
	assertNoFailureKind(t, report, "persistence")
}

// TestParserCancelPreservesIndexedCount pins preservation for the parser
// handler with a two-session external SQLite fixture (replicated here
// because createFixtureExternalDB lives in the external indexer_test
// package, while this file is package indexer).
func TestParserCancelPreservesIndexedCount(t *testing.T) {
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "seek.db")
	db, err := store.Open(dbPath)
	if err != nil {
		storetest.SkipIfFTS5Disabled(t, err)
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	extPath := filepath.Join(tmp, "external.db")
	createCancelParserFixture(t, extPath)

	overrideDir := filepath.Join(tmp, ".config", "seek", "parsers")
	if err := os.MkdirAll(overrideDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", tmp)
	t.Setenv("USERPROFILE", tmp)

	schemaContent := fmt.Sprintf(`
format: 1
name: cancel-fixture
description: test
sources:
  - driver: sqlite
    paths: ["%s"]
    versions:
      - version: 1
        sessions:
          query: SELECT id, title, directory, parent_id, time_updated FROM session
          id: id
          title: title
          cursor: time_updated
          cursor_format: epoch_ms
          metadata:
            workspace: directory
        messages:
          query: |
            SELECT json_extract(m.data,'$.role') AS role,
                   json_extract(p.data,'$.text') AS content
            FROM message m JOIN part p ON p.message_id = m.id
            WHERE m.session_id = :session_id
            ORDER BY m.time_created
          role: role
          content: content
`, filepath.ToSlash(extPath))
	if err := os.WriteFile(filepath.Join(overrideDir, "cancel-fixture.yaml"), []byte(schemaContent), 0o644); err != nil {
		t.Fatal(err)
	}

	col, err := db.CreateParserCollection("cancel-fixture-convs", extPath, "*", "cancel-fixture")
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	idx := NewWithDependencies(cfgFromTest(t, tmp, dbPath), db, nil, cancelAfterWriter(cancel, 1))
	idx.WithLogger(nopLogger{})

	report, err := idx.SyncCollectionWithReport(ctx, col, nopLogger{})
	assertCancelPreservedIndexed(t, report, err, 1)
	assertNoFailureKind(t, report, "persistence")
}

func createCancelParserFixture(t *testing.T, path string) {
	t.Helper()
	os.Remove(path)
	extDB, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatalf("open external: %v", err)
	}
	defer extDB.Close()

	for _, stmt := range []string{
		`CREATE TABLE session (id TEXT PRIMARY KEY, title TEXT, directory TEXT, parent_id TEXT, time_updated INTEGER)`,
		`CREATE TABLE message (id TEXT PRIMARY KEY, session_id TEXT, time_created INTEGER, data TEXT)`,
		`CREATE TABLE part (id TEXT PRIMARY KEY, message_id TEXT, session_id TEXT, time_created INTEGER, data TEXT)`,
	} {
		if _, err := extDB.Exec(stmt); err != nil {
			t.Fatalf("exec %q: %v", stmt, err)
		}
	}

	ts := int64(1786216319613)
	sessions := []struct{ id, title, msgID, text string }{
		{"sess-a", "Alpha", "m1", "hello world a"},
		{"sess-b", "Beta", "m2", "hello world b"},
	}
	for i, sess := range sessions {
		partID := fmt.Sprintf("p%d", i+1)
		if _, err := extDB.Exec(`INSERT INTO session (id, title, directory, parent_id, time_updated) VALUES (?, ?, ?, ?, ?)`,
			sess.id, sess.title, "/project/a", "", ts); err != nil {
			t.Fatal(err)
		}
		if _, err := extDB.Exec(`INSERT INTO message (id, session_id, time_created, data) VALUES (?, ?, ?, ?)`,
			sess.msgID, sess.id, ts, `{"role":"user"}`); err != nil {
			t.Fatal(err)
		}
		if _, err := extDB.Exec(`INSERT INTO part (id, message_id, session_id, time_created, data) VALUES (?, ?, ?, ?, ?)`,
			partID, sess.msgID, sess.id, ts, fmt.Sprintf(`{"type":"text","text":%q}`, sess.text)); err != nil {
			t.Fatal(err)
		}
	}
}

// TestExtractorErrorPreservesScanIssuesCount pins that scanIssues recorded
// by cleanupOrphansAfterScan are not dropped from report.Failed when
// extractorFor returns an error before the per-file loop.
func TestExtractorErrorPreservesScanIssuesCount(t *testing.T) {
	cases := []struct {
		name    string
		colType store.CollectionType
		pattern string
		file    string
	}{
		{name: "documents", colType: store.CollectionTypeDocuments, pattern: "", file: "broken.txt"},
		{name: "pdf", colType: store.CollectionTypePDF, pattern: "*.pdf", file: "broken.pdf"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			brokenPath := filepath.Join(root, tc.file)
			if err := os.Symlink(filepath.Join(root, "missing-"+tc.file), brokenPath); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}

			db, tmp, dbPath := openCancelTestStore(t)
			col, err := db.CreateCollection(tc.name, tc.colType, root, tc.pattern)
			if err != nil {
				t.Fatal(err)
			}

			idx := NewWithDependencies(cfgFromTest(t, tmp, dbPath), db, nil, db)
			idx.WithLogger(nopLogger{})

			report, err := idx.SyncCollectionWithReport(context.Background(), col, nopLogger{})
			if err == nil || !strings.Contains(err.Error(), "extractor:") {
				t.Fatalf("err = %v, want extractor error", err)
			}
			// 1 scan issue recorded by cleanupOrphansAfterScan + 1 collection-level
			// failure added by SyncCollectionWithReport.
			if report.Failed != 2 {
				t.Errorf("report.Failed = %d, want 2 (1 scan issue + 1 collection failure)", report.Failed)
			}
			if len(report.Errors) != 2 {
				t.Errorf("len(report.Errors) = %d, want 2: %+v", len(report.Errors), report.Errors)
			}
		})
	}
}
