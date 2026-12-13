package store

import (
	"context"
	"encoding/gob"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// T5 (audit 2026-11-21): pin the restore-path invariants that the P1
// spool-to-temp-file redesign of BackupEmbeddingSpace will need to preserve.
// The existing TestRestoreEmbeddingSpaceRestoresFTSContent covers FTS/image/
// fast-field/chunk revert; these tests add the profile row, the rollback
// invariant, the empty-backup full clear, and the compatible-index fallback.

func TestRestoreEmbeddingSpaceRestoresProfileRow(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	original := testProfile("model-a", 3)
	if err := s.ClaimEmbeddingProfile(ctx, original); err != nil {
		t.Fatalf("claim original: %v", err)
	}
	insertVecDoc(t, s, "doc", [][]float32{{0.1, 0.2, 0.3}})
	backup, err := s.BackupEmbeddingSpace(ctx)
	if err != nil {
		t.Fatalf("BackupEmbeddingSpace: %v", err)
	}

	// Move the store to a different vector space (destructive reindex path).
	if err := s.ResetEmbeddingSpaceForProfile(ctx, testProfile("model-b", 5)); err != nil {
		t.Fatalf("switch profile: %v", err)
	}

	if err := s.RestoreEmbeddingSpace(ctx, backup); err != nil {
		t.Fatalf("RestoreEmbeddingSpace: %v", err)
	}
	stored, err := s.GetEmbeddingProfile(ctx)
	if err != nil {
		t.Fatalf("GetEmbeddingProfile: %v", err)
	}
	if stored == nil || stored.Fingerprint != original.ComputeFingerprint() {
		t.Errorf("profile after restore = %v, want original %s", stored, original.ComputeFingerprint())
	}
}

func TestRestoreEmbeddingSpaceRollsBackOnChunkFailure(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	if err := s.ClaimEmbeddingProfile(ctx, testProfile("model-a", 3)); err != nil {
		t.Fatalf("claim: %v", err)
	}
	insertVecDoc(t, s, "doc", [][]float32{{0.1, 0.2, 0.3}})
	var docID int64
	if err := s.db.QueryRow(`SELECT id FROM documents LIMIT 1`).Scan(&docID); err != nil {
		t.Fatalf("document id: %v", err)
	}
	backup, err := s.BackupEmbeddingSpace(ctx)
	if err != nil {
		t.Fatalf("BackupEmbeddingSpace: %v", err)
	}

	// Mutate the store after the backup, then append an FK-violating chunk
	// record to the backup spool: the chunk references a document absent from
	// the snapshot, so the re-insert fails the FK and the whole restore must
	// roll back, leaving the post-backup mutations in place.
	if _, err := s.db.ExecContext(ctx, `UPDATE chunks SET content = 'mutated' WHERE document_id = ?`, docID); err != nil {
		t.Fatalf("mutate chunk: %v", err)
	}
	f, err := os.OpenFile(backup.spoolPath, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatalf("open spool: %v", err)
	}
	if err := gob.NewEncoder(f).Encode(spoolRecord{Kind: spoolKindChunk, Chunk: embeddingChunkBackup{DocumentID: docID + 100, Seq: 0}}); err != nil {
		t.Fatalf("append corrupt record: %v", err)
	}
	f.Close()

	if err := s.RestoreEmbeddingSpace(ctx, backup); err == nil {
		t.Fatal("RestoreEmbeddingSpace succeeded with an FK-violating backup")
	}
	var content string
	if err := s.db.QueryRowContext(ctx, `SELECT content FROM chunks WHERE document_id = ?`, docID).Scan(&content); err != nil {
		t.Fatalf("read chunk: %v", err)
	}
	if content != "mutated" {
		t.Errorf("chunk content = %q, want post-backup mutation (restore must not have applied)", content)
	}
}

// TestRestoreFailureLeavesGenerationUnproven pins the provenance side of
// a failed restore: RestoreEmbeddingSpace invalidates the generation
// before replaying, so a restore that fails mid-replay (FK violation
// here) must leave the graph uncertified rather than still claiming the
// pre-restore DB state.
func TestRestoreFailureLeavesGenerationUnproven(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	if err := s.ClaimEmbeddingProfile(ctx, testProfile("model-a", 3)); err != nil {
		t.Fatalf("claim: %v", err)
	}
	insertVecDoc(t, s, "doc", [][]float32{{0.1, 0.2, 0.3}})
	idx := generationTestIndex(t, s)
	if _, err := s.syncVectorIndexFullContext(ctx); err != nil {
		t.Fatalf("full sync: %v", err)
	}
	if idx.ManifestGeneration() == "" {
		t.Fatal("precondition: generation proven after full sync")
	}
	var docID int64
	if err := s.db.QueryRow(`SELECT id FROM documents LIMIT 1`).Scan(&docID); err != nil {
		t.Fatalf("document id: %v", err)
	}
	backup, err := s.BackupEmbeddingSpace(ctx)
	if err != nil {
		t.Fatalf("BackupEmbeddingSpace: %v", err)
	}
	f, err := os.OpenFile(backup.spoolPath, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatalf("open spool: %v", err)
	}
	if err := gob.NewEncoder(f).Encode(spoolRecord{Kind: spoolKindChunk, Chunk: embeddingChunkBackup{DocumentID: docID + 100, Seq: 0}}); err != nil {
		t.Fatalf("append corrupt record: %v", err)
	}
	f.Close()

	if err := s.RestoreEmbeddingSpace(ctx, backup); err == nil {
		t.Fatal("RestoreEmbeddingSpace succeeded with an FK-violating backup")
	}
	if got := idx.ManifestGeneration(); got != "" {
		t.Errorf("generation after failed restore = %q, want unproven", got)
	}
}

// TestRestoreEmbeddingSpaceAbsFTSRowStaysAbsent pins the FTS tri-state: a
// document snapshot without an FTS row must round-trip absent, not be
// resynthesized (rebuildFTSFromDocuments is lossy and cannot replace the
// backup).
func TestRestoreEmbeddingSpaceAbsFTSRowStaysAbsent(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	if err := s.ClaimEmbeddingProfile(ctx, testProfile("model-a", 3)); err != nil {
		t.Fatalf("claim: %v", err)
	}
	insertVecDoc(t, s, "present", [][]float32{{0.1, 0.2, 0.3}})
	insertVecDoc(t, s, "absent", [][]float32{{0.4, 0.5, 0.6}})
	var presentID, absentID int64
	if err := s.db.QueryRow(`SELECT id FROM documents WHERE title = 'present'`).Scan(&presentID); err != nil {
		t.Fatalf("present document id: %v", err)
	}
	if err := s.db.QueryRow(`SELECT id FROM documents WHERE title = 'absent'`).Scan(&absentID); err != nil {
		t.Fatalf("absent document id: %v", err)
	}
	if err := s.UpsertFTSContext(ctx, presentID, "present title", "present searchable content"); err != nil {
		t.Fatalf("seed present FTS: %v", err)
	}
	// Documents without FTS content are part of real indexes (legacy image
	// documents, FTS rebuild gaps); the snapshot must preserve their absence.
	if _, err := s.db.Exec(`DELETE FROM documents_fts WHERE rowid = ?`, absentID); err != nil {
		t.Fatalf("drop FTS row: %v", err)
	}
	backup, err := s.BackupEmbeddingSpace(ctx)
	if err != nil {
		t.Fatalf("BackupEmbeddingSpace: %v", err)
	}

	// Mutate the surviving FTS row so a restore that lost the tri-state would
	// rewrite it identically to the snapshot and hide the bug.
	if _, err := s.db.Exec(`UPDATE documents_fts SET content = 'mutated'`); err != nil {
		t.Fatalf("mutate FTS: %v", err)
	}
	if err := s.RestoreEmbeddingSpace(ctx, backup); err != nil {
		t.Fatalf("RestoreEmbeddingSpace: %v", err)
	}
	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM documents_fts`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("FTS rows after restore = %d, want exactly the one present row", count)
	}
	var content string
	if err := s.db.QueryRow(`SELECT content FROM documents_fts`).Scan(&content); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(content, "mutated") {
		t.Errorf("FTS content = %q, want the snapshot value", content)
	}
}

// TestBackupRestoreWithoutFastFieldsTable pins the legacy-index tolerance:
// both the snapshot and the restore must work when the fast_fields table
// does not exist.
func TestBackupRestoreWithoutFastFieldsTable(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	if err := s.ClaimEmbeddingProfile(ctx, testProfile("model-a", 3)); err != nil {
		t.Fatalf("claim: %v", err)
	}
	insertVecDoc(t, s, "doc", [][]float32{{0.1, 0.2, 0.3}})
	if _, err := s.db.Exec(`DROP TABLE fast_fields`); err != nil {
		t.Fatalf("drop fast_fields: %v", err)
	}

	backup, err := s.BackupEmbeddingSpace(ctx)
	if err != nil {
		t.Fatalf("BackupEmbeddingSpace without fast_fields: %v", err)
	}
	if err := s.ResetEmbeddingSpaceForProfile(ctx, testProfile("model-b", 5)); err != nil {
		t.Fatalf("switch profile: %v", err)
	}
	if err := s.RestoreEmbeddingSpace(ctx, backup); err != nil {
		t.Fatalf("RestoreEmbeddingSpace without fast_fields: %v", err)
	}
	stored, err := s.GetEmbeddingProfile(ctx)
	if err != nil || stored == nil || stored.Fingerprint != testProfile("model-a", 3).ComputeFingerprint() {
		t.Errorf("profile after restore = %v (err %v), want original", stored, err)
	}
}

// TestOpenSweepsStaleSpool pins the crash hygiene: a leftover embedding
// backup spool next to the database is dead weight (the backup is
// process-local by design), and Open removes it instead of resurrecting a
// stale snapshot.
func TestOpenSweepsStaleSpool(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "sweep.db")
	if err := os.WriteFile(dbPath+spoolSuffix+"stale", []byte("junk"), 0600); err != nil {
		t.Fatal(err)
	}
	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()
	if _, err := os.Stat(dbPath + spoolSuffix + "stale"); !os.IsNotExist(err) {
		t.Fatalf("stale spool survived Open: %v", err)
	}
}

// TestRestoreConsumedBackupErrors pins the consume contract: a snapshot
// already restored (or discarded) must error on a second restore instead of
// silently replaying a stale space, and Discard removes the spool file.
func TestRestoreConsumedBackupErrors(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	if err := s.ClaimEmbeddingProfile(ctx, testProfile("model-a", 3)); err != nil {
		t.Fatalf("claim: %v", err)
	}
	insertVecDoc(t, s, "doc", [][]float32{{0.1, 0.2, 0.3}})
	backup, err := s.BackupEmbeddingSpace(ctx)
	if err != nil {
		t.Fatalf("BackupEmbeddingSpace: %v", err)
	}
	spool := backup.spoolPath
	if err := s.RestoreEmbeddingSpace(ctx, backup); err != nil {
		t.Fatalf("first restore: %v", err)
	}
	if _, err := os.Stat(spool); !os.IsNotExist(err) {
		t.Fatalf("restore left the spool file behind: %v", err)
	}
	if err := s.RestoreEmbeddingSpace(ctx, backup); err == nil {
		t.Fatal("second restore of a consumed backup must error")
	}

	discarded, err := s.BackupEmbeddingSpace(ctx)
	if err != nil {
		t.Fatalf("BackupEmbeddingSpace: %v", err)
	}
	spool = discarded.spoolPath
	discarded.Discard()
	discarded.Discard() // idempotent
	if _, err := os.Stat(spool); !os.IsNotExist(err) {
		t.Fatalf("Discard left the spool file behind: %v", err)
	}
	if err := s.RestoreEmbeddingSpace(ctx, discarded); err == nil {
		t.Fatal("restore of a discarded backup must error")
	}
}

func TestRestoreEmbeddingSpaceEmptyBackupClearsAll(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	if err := s.ClaimEmbeddingProfile(ctx, testProfile("model-a", 3)); err != nil {
		t.Fatalf("claim: %v", err)
	}
	insertVecDoc(t, s, "doc", [][]float32{{0.1, 0.2, 0.3}})
	s.SetVectorIndex(newLinearIndex(3))
	if err := s.SyncVectorIndexContext(ctx); err != nil {
		t.Fatalf("SyncVectorIndexContext: %v", err)
	}

	// A nil backup is a no-op.
	if err := s.RestoreEmbeddingSpace(ctx, nil); err != nil {
		t.Fatalf("RestoreEmbeddingSpace(nil): %v", err)
	}
	if s.vector().Len() != 1 {
		t.Fatalf("nil backup must be a no-op, vector len = %d", s.vector().Len())
	}

	// An empty (not nil) backup represents "the old space had nothing": the
	// restore clears all documents and the profile row.
	if err := s.RestoreEmbeddingSpace(ctx, &EmbeddingSpaceBackup{}); err != nil {
		t.Fatalf("RestoreEmbeddingSpace(empty): %v", err)
	}
	var docCount int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM documents`).Scan(&docCount); err != nil {
		t.Fatalf("count documents: %v", err)
	}
	if docCount != 0 {
		t.Errorf("documents after empty restore = %d, want 0", docCount)
	}
	if stored, err := s.GetEmbeddingProfile(ctx); err != nil || stored != nil {
		t.Errorf("profile after empty restore = %v (err %v), want nil", stored, err)
	}
}

func TestRestoreEmbeddingSpaceCompatibleIndexFallback(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	oldProfile := testProfile("model-a", 5)
	if err := s.ClaimEmbeddingProfile(ctx, oldProfile); err != nil {
		t.Fatalf("claim old: %v", err)
	}
	insertVecDoc(t, s, "doc5", [][]float32{{0.1, 0.2, 0.3, 0.4, 0.5}})
	backup, err := s.BackupEmbeddingSpace(ctx)
	if err != nil {
		t.Fatalf("BackupEmbeddingSpace: %v", err)
	}

	// Move to a different vector space with a narrower index, and make the
	// index non-trivially populated so the first post-restore sync fails on
	// the dimension mismatch and the compatible-index fallback must build a
	// replacement index for the restored profile.
	if err := s.ResetEmbeddingSpaceForProfile(ctx, testProfile("model-b", 3)); err != nil {
		t.Fatalf("ResetEmbeddingSpaceForProfile: %v", err)
	}
	insertVecDoc(t, s, "doc3", [][]float32{{0.1, 0.2, 0.3}})
	s.SetVectorIndex(newLinearIndex(3))
	if err := s.SyncVectorIndexContext(ctx); err != nil {
		t.Fatalf("sync narrow index: %v", err)
	}

	if err := s.RestoreEmbeddingSpace(ctx, backup); err != nil {
		t.Fatalf("RestoreEmbeddingSpace: %v", err)
	}
	// The active index must now match the restored 5-dimensional space.
	if err := s.vector().Add(999, []float32{0.1, 0.2, 0.3, 0.4, 0.5}); err != nil {
		t.Errorf("restored index rejected the 5-dim space: %v", err)
	}
	if err := s.vector().Add(998, []float32{0.1, 0.2, 0.3}); err == nil {
		t.Error("restored index accepted the old 3-dim space")
	}
	stored, err := s.GetEmbeddingProfile(ctx)
	if err != nil || stored == nil || stored.Fingerprint != oldProfile.ComputeFingerprint() {
		t.Errorf("profile after fallback restore = %v (err %v), want model-a/5", stored, err)
	}
}

// TestBackupSpoolIsPrivateAndPidTagged pins the spool file hygiene: the
// snapshot holds the whole corpus, so it must be owner-only (0600) from
// creation — CreateTemp alone honors the umask — and its name must carry
// this process's pid so a concurrent Open can tell a live backup from a
// crash leftover.
func TestBackupSpoolIsPrivateAndPidTagged(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	if err := s.ClaimEmbeddingProfile(ctx, testProfile("model-a", 3)); err != nil {
		t.Fatalf("claim: %v", err)
	}
	insertVecDoc(t, s, "doc", [][]float32{{0.1, 0.2, 0.3}})
	backup, err := s.BackupEmbeddingSpace(ctx)
	if err != nil {
		t.Fatalf("BackupEmbeddingSpace: %v", err)
	}
	defer backup.Discard()
	if !strings.Contains(backup.spoolPath, spoolSuffix+strconv.Itoa(os.Getpid())+"-") {
		t.Fatalf("spool path %q does not carry this pid", backup.spoolPath)
	}
	// POSIX perm bits are meaningless on Windows (ACLs instead), so the
	// 0600 assertion is POSIX-only; the pid tagging above holds everywhere
	// and is the sweep-safety property Windows CI must still see.
	if runtime.GOOS != "windows" {
		info, err := os.Stat(backup.spoolPath)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0600 {
			t.Fatalf("spool perm = %04o, want 0600", got)
		}
	}
}

// TestOpenSweepKeepsLiveSpoolAndRemovesDead pins the concurrent-Open
// contract: a second Open of the same database must not delete the first
// store's live backup spool (in-process registry), while a spool whose
// embedded pid is dead is swept. Both platforms probe pid liveness
// (POSIX signal-0; Windows OpenProcess + GetExitCodeProcess — see
// processAlive), failing safe toward alive on any doubt. A same-prefix
// directory is never removed on any platform.
func TestOpenSweepKeepsLiveSpoolAndRemovesDead(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "sweep.db")
	s1, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open1: %v", err)
	}
	defer s1.Close()
	ctx := context.Background()
	if err := s1.ClaimEmbeddingProfile(ctx, testProfile("model-a", 3)); err != nil {
		t.Fatalf("claim: %v", err)
	}
	insertVecDoc(t, s1, "doc", [][]float32{{0.1, 0.2, 0.3}})
	backup, err := s1.BackupEmbeddingSpace(ctx)
	if err != nil {
		t.Fatalf("BackupEmbeddingSpace: %v", err)
	}
	defer backup.Discard()

	dead := dbPath + spoolSuffix + "999999999-dead"
	if err := os.WriteFile(dead, []byte("junk"), 0600); err != nil {
		t.Fatal(err)
	}
	dirSpool := dbPath + spoolSuffix + "999999999-dir"
	if err := os.Mkdir(dirSpool, 0700); err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dirSpool)

	s2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open2: %v", err)
	}
	defer s2.Close()
	if _, err := os.Stat(backup.spoolPath); err != nil {
		t.Fatalf("concurrent Open deleted the live spool: %v", err)
	}
	if _, err := os.Stat(dead); !os.IsNotExist(err) {
		t.Fatalf("dead-pid spool survived the sweep: %v", err)
	}
	if _, err := os.Stat(dirSpool); err != nil {
		t.Fatalf("sweep removed a same-prefix directory: %v", err)
	}
	// The live backup still restores cleanly after the concurrent open.
	if err := s1.RestoreEmbeddingSpace(ctx, backup); err != nil {
		t.Fatalf("restore after concurrent Open: %v", err)
	}
}

// TestProcessAliveDistinguishesSelfFromDeadPID pins the liveness probe
// behind the spool sweep on both platforms: this process is alive, a
// pid far beyond any real process table is gone.
func TestProcessAliveDistinguishesSelfFromDeadPID(t *testing.T) {
	if !processAlive(os.Getpid()) {
		t.Fatal("own pid must report alive")
	}
	if processAlive(999999999) {
		t.Fatal("dead pid 999999999 must report gone")
	}
	if spoolOwnerAlive("db.db" + spoolSuffix + "999999999-dead") {
		t.Fatal("spool with a dead owner pid must report gone")
	}
}

// TestRestoreMissingSpoolErrorsWithoutClearing pins the missing-spool
// path: a spool deleted between backup and restore must error before
// any row is touched, not replay as an empty snapshot and clear the
// corpus.
func TestRestoreMissingSpoolErrorsWithoutClearing(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	if err := s.ClaimEmbeddingProfile(ctx, testProfile("model-a", 3)); err != nil {
		t.Fatalf("claim: %v", err)
	}
	insertVecDoc(t, s, "doc", [][]float32{{0.1, 0.2, 0.3}})
	backup, err := s.BackupEmbeddingSpace(ctx)
	if err != nil {
		t.Fatalf("BackupEmbeddingSpace: %v", err)
	}
	if err := os.Remove(backup.spoolPath); err != nil {
		t.Fatal(err)
	}
	defaultSpoolRegistry.deregister(backup.spoolPath)
	if err := s.RestoreEmbeddingSpace(ctx, backup); err == nil {
		t.Fatal("restore with a missing spool must error")
	}
	var count int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM documents`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("documents after missing-spool restore = %d, want the corpus untouched", count)
	}
}

// TestRestoreTruncatedSpoolRollsBack pins the partial-spool path: a
// truncated gob stream (crash mid-write is prevented by the backup
// failing first, but external truncation must still roll back) errors
// and leaves the store unchanged. The truncation point is platform-
// independent within this test corpus: the half-way cut lands inside a
// record on every platform (the gob stream has no platform-dependent
// framing), so decode fails and the transaction rolls back; the sqlite3
// blob round-trip is byte-exact on both POSIX and Windows.
func TestRestoreTruncatedSpoolRollsBack(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	if err := s.ClaimEmbeddingProfile(ctx, testProfile("model-a", 3)); err != nil {
		t.Fatalf("claim: %v", err)
	}
	insertVecDoc(t, s, "doc", [][]float32{{0.1, 0.2, 0.3}})
	backup, err := s.BackupEmbeddingSpace(ctx)
	if err != nil {
		t.Fatalf("BackupEmbeddingSpace: %v", err)
	}
	info, err := os.Stat(backup.spoolPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(backup.spoolPath, info.Size()/2); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE chunks SET content = 'mutated'`); err != nil {
		t.Fatalf("mutate: %v", err)
	}
	if err := s.RestoreEmbeddingSpace(ctx, backup); err == nil {
		t.Fatal("restore of a truncated spool must error")
	}
	var content string
	if err := s.db.QueryRowContext(ctx, `SELECT content FROM chunks LIMIT 1`).Scan(&content); err != nil {
		t.Fatal(err)
	}
	if content != "mutated" {
		t.Fatalf("chunk content = %q, want the post-backup mutation (restore rolled back)", content)
	}
}

// TestCloseRemovesUnconsumedSpool pins the leak path: a backup that was
// neither restored nor discarded (caller bug or early return) must not
// leave its spool behind when the store closes.
func TestCloseRemovesUnconsumedSpool(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "close.db")
	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	ctx := context.Background()
	if err := s.ClaimEmbeddingProfile(ctx, testProfile("model-a", 3)); err != nil {
		t.Fatalf("claim: %v", err)
	}
	insertVecDoc(t, s, "doc", [][]float32{{0.1, 0.2, 0.3}})
	backup, err := s.BackupEmbeddingSpace(ctx)
	if err != nil {
		t.Fatalf("BackupEmbeddingSpace: %v", err)
	}
	spool := backup.spoolPath
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(spool); !os.IsNotExist(err) {
		t.Fatalf("unconsumed spool survived Close: %v", err)
	}
}
