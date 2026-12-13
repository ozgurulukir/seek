// Embedding-space backup and restore: the recoverable snapshot behind a
// destructive reindex (see CollectionService.reindexCollections). The
// snapshot streams to a spool file next to the database instead of
// materializing the whole index in heap, so peak memory during a reindex is
// one scan page plus a small RAM index of document IDs — not the entire
// corpus text plus every embedding blob.
//
// The backup is process-local by design: restore happens in the same run
// that took the snapshot, so a crash loses the spool (the pre-spool memory
// backup died with the process too), and Open sweeps leftover spool files.

package store

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/ozgurulukir/seek/internal/config"
)

// spoolSuffix separates the embedding-backup spool files from the database
// they belong to ("<db>.embedbak-<pid>-<random>"; see spool_file.go).
const spoolSuffix = ".embedbak-"

// spoolRecord kinds, in replay order: every document record precedes every
// chunk record, and chunks precede fast fields, so replaying the stream in
// order never violates the chunks/fast_fields foreign keys on documents.
const (
	spoolKindDocument byte = 'd'
	spoolKindChunk    byte = 'c'
	spoolKindField    byte = 'f'
)

// EmbeddingSpaceBackup is a recoverable snapshot used by collection reindex.
type EmbeddingSpaceBackup struct {
	// profile stays in RAM: the compatible-index fallback needs it after the
	// restore transaction.
	profile *EmbeddingProfile
	// documentIDs holds the snapshot's document IDs for the absent-ID purge;
	// 8 bytes per document, no content.
	documentIDs map[int64]struct{}
	// spoolPath names the gob stream of records; "" is the in-memory empty
	// snapshot (a full clear on restore).
	spoolPath string
	// consumed marks a snapshot whose restore already ran (or that was
	// discarded): a second restore would silently replay a stale space.
	consumed bool
}

// embeddingDocumentBackup is one snapshot row of documents joined with its
// FTS content. ftsPresent preserves the tri-state of the FTS row: documents
// without FTS content must round-trip absent, and rebuilding from chunk
// text is lossy (it synthesizes rows for chunkless documents). DocumentID
// comes first so the row's identity survives gob's zero-field omission
// (SQLite AUTOINCREMENT starts at 1, so a real id is never zero).
type embeddingDocumentBackup struct {
	DocumentID          int64
	CollectionID        sql.NullInt64
	Path                string
	Title               sql.NullString
	FtsTitle            string
	FtsContent          string
	FtsPresent          bool
	ContentHash         sql.NullString
	Mtime               sql.NullFloat64
	LineCount           sql.NullInt64
	CreatedAt           sql.NullString
	UpdatedAt           sql.NullString
	Metadata            sql.NullString
	SemanticFingerprint sql.NullString
	SemanticStatus      sql.NullString
	SemanticBasis       sql.NullString
	SemanticSourceHash  sql.NullString
}

type fastFieldBackup struct {
	DocID      int64
	FieldName  string
	FieldValue sql.NullString
}

type embeddingChunkBackup struct {
	DocumentID  int64
	Seq         int
	Content     string
	ContentZstd []byte
	Embedding   []byte
	ChunkType   int
	ImagePath   sql.NullString
	StartLine   int
	EndLine     int
	CreatedAt   string
}

// spoolRecord is one tagged row of the spool stream. Only the field group
// named by Kind carries data; gob omits zero fields.
type spoolRecord struct {
	Kind  byte
	Doc   embeddingDocumentBackup
	Chunk embeddingChunkBackup
	Field fastFieldBackup
}

// BackupEmbeddingSpace snapshots the old vector space before a destructive
// reindex, streaming every table row into a spool file next to the database.
// It is intentionally private in spirit: callers must restore the snapshot
// only when the reindex operation did not complete, and must Discard it when
// it did.
func (s *Store) BackupEmbeddingSpace(ctx context.Context) (*EmbeddingSpaceBackup, error) {
	profile, err := s.GetEmbeddingProfile(ctx)
	if err != nil {
		return nil, err
	}
	spoolPath, err := s.createSpool()
	if err != nil {
		return nil, err
	}
	fail := func(err error) (*EmbeddingSpaceBackup, error) {
		defaultSpoolRegistry.deregister(spoolPath)
		os.Remove(spoolPath)
		return nil, fmt.Errorf("write embedding space backup: %w", err)
	}
	f, err := os.OpenFile(spoolPath, os.O_WRONLY|os.O_TRUNC, config.DefaultPrivateFilePerms)
	if err != nil {
		return fail(err)
	}
	w := bufio.NewWriter(f)
	enc := gob.NewEncoder(w)
	writeRecord := func(rec spoolRecord) bool {
		if err := enc.Encode(rec); err != nil {
			f.Close()
			return false
		}
		return true
	}

	// Documents (with their FTS content) first: replay needs every document
	// row in place before any chunk references it.
	rows, err := s.db.QueryContext(ctx, `SELECT d.id, d.collection_id, d.path, d.title,
		f.title, f.content, d.content_hash, d.mtime, d.line_count, d.created_at, d.updated_at,
		d.metadata, d.semantic_fingerprint, d.semantic_status, d.semantic_basis, d.semantic_source_hash
		FROM documents d
		LEFT JOIN documents_fts f ON f.rowid = d.id
		ORDER BY d.id`)
	if err != nil {
		return fail(fmt.Errorf("snapshot embedding documents: %w", err))
	}
	documentIDs := make(map[int64]struct{})
	scanDoc := func(scan func(...any) error) (embeddingDocumentBackup, error) {
		var document embeddingDocumentBackup
		var ftsTitle, ftsContent sql.NullString
		err := scan(&document.DocumentID, &document.CollectionID, &document.Path, &document.Title,
			&ftsTitle, &ftsContent, &document.ContentHash, &document.Mtime, &document.LineCount,
			&document.CreatedAt, &document.UpdatedAt, &document.Metadata, &document.SemanticFingerprint,
			&document.SemanticStatus, &document.SemanticBasis, &document.SemanticSourceHash)
		document.FtsTitle = ftsTitle.String
		document.FtsContent = ftsContent.String
		document.FtsPresent = ftsTitle.Valid || ftsContent.Valid
		return document, err
	}
	scanErr := func(what string, err error) error {
		rows.Close()
		return fmt.Errorf("%s: %w", what, err)
	}
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return fail(scanErr("read embedding snapshot", err))
		}
		document, err := scanDoc(rows.Scan)
		if err != nil {
			return fail(scanErr("scan embedding document snapshot", err))
		}
		documentIDs[document.DocumentID] = struct{}{}
		if !writeRecord(spoolRecord{Kind: spoolKindDocument, Doc: document}) {
			return fail(errors.New("encode document record"))
		}
	}
	if err := rows.Err(); err != nil {
		return fail(scanErr("read embedding snapshot", err))
	}
	rows.Close()

	// Chunks: content, compressed content, and the embedding blob all round-trip.
	chunkRows, err := s.db.QueryContext(ctx, `SELECT document_id, seq, content, content_zstd, embedding, COALESCE(chunk_type, 0), image_path,
		COALESCE(start_line, 0), COALESCE(end_line, 0), created_at FROM chunks ORDER BY document_id, seq`)
	if err != nil {
		return fail(fmt.Errorf("snapshot embedding chunks: %w", err))
	}
	for chunkRows.Next() {
		if err := ctx.Err(); err != nil {
			return fail(scanErr("read embedding chunk snapshot", err))
		}
		var chunk embeddingChunkBackup
		if err := chunkRows.Scan(&chunk.DocumentID, &chunk.Seq, &chunk.Content, &chunk.ContentZstd, &chunk.Embedding, &chunk.ChunkType, &chunk.ImagePath, &chunk.StartLine, &chunk.EndLine, &chunk.CreatedAt); err != nil {
			chunkRows.Close()
			return fail(scanErr("scan embedding chunk snapshot", err))
		}
		if !writeRecord(spoolRecord{Kind: spoolKindChunk, Chunk: chunk}) {
			chunkRows.Close()
			return fail(errors.New("encode chunk record"))
		}
	}
	if err := chunkRows.Err(); err != nil {
		chunkRows.Close()
		return fail(scanErr("read embedding chunk snapshot", err))
	}
	chunkRows.Close()

	// Fast fields live in a table old indexes may not have; the same
	// tolerance applies symmetrically on restore.
	fieldRows, err := s.db.QueryContext(ctx, `SELECT doc_id, field_name, field_value FROM fast_fields ORDER BY doc_id, field_name`)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) && !strings.Contains(err.Error(), "no such table") {
			return fail(fmt.Errorf("snapshot fast fields: %w", err))
		}
		fieldRows = nil
	}
	if fieldRows != nil {
		defer fieldRows.Close()
		for fieldRows.Next() {
			if err := ctx.Err(); err != nil {
				return fail(scanErr("read fast field snapshot", err))
			}
			var field fastFieldBackup
			if err := fieldRows.Scan(&field.DocID, &field.FieldName, &field.FieldValue); err != nil {
				return fail(scanErr("scan fast field snapshot", err))
			}
			if !writeRecord(spoolRecord{Kind: spoolKindField, Field: field}) {
				return fail(errors.New("encode fast field record"))
			}
		}
		if err := fieldRows.Err(); err != nil {
			return fail(scanErr("read fast field snapshot", err))
		}
	}

	if err := w.Flush(); err != nil {
		return fail(fmt.Errorf("flush embedding space backup: %w", err))
	}
	if err := f.Close(); err != nil {
		return fail(err)
	}
	return &EmbeddingSpaceBackup{profile: profile, documentIDs: documentIDs, spoolPath: spoolPath}, nil
}

// createSpool makes the spool file next to the database: same filesystem, so
// the file inherits the DB's private-data location and the Open sweep finds
// leftovers after a crash. The name embeds this process's pid so a
// concurrent Open can tell a live backup from a crash leftover, and the
// file is tightened to the private mode immediately: CreateTemp honors
// the umask (0644 at umask 022), which would leave the corpus copy
// world-readable until the later rewrite.
func (s *Store) createSpool() (string, error) {
	f, err := os.CreateTemp(filepath.Dir(s.dbPath), spoolFileName(s.dbPath))
	if err != nil {
		return "", fmt.Errorf("create embedding backup spool: %w", err)
	}
	name := f.Name()
	if err := f.Chmod(config.DefaultPrivateFilePerms); err != nil {
		f.Close()
		os.Remove(name)
		return "", fmt.Errorf("tighten embedding backup spool permissions: %w", err)
	}
	f.Close()
	if s.ownedSpools == nil {
		s.ownedSpools = newSpoolRegistry()
	}
	s.ownedSpools.register(name)
	defaultSpoolRegistry.register(name)
	return name, nil
}

// Discard drops the snapshot without restoring it (the reindex succeeded).
// It is idempotent and safe to call after a restore consumed the snapshot.
func (b *EmbeddingSpaceBackup) Discard() {
	b.consume()
}

// consume marks the snapshot dead and removes its spool file.
func (b *EmbeddingSpaceBackup) consume() {
	if b.consumed {
		return
	}
	b.consumed = true
	if b.spoolPath != "" {
		defaultSpoolRegistry.deregister(b.spoolPath)
		os.Remove(b.spoolPath)
		b.spoolPath = ""
	}
}

// restoreDeleteBatchSize bounds the batched document purge during a restore
// (SQLite host-parameter limit; see the batching convention in AGENTS.md).
const restoreDeleteBatchSize = 500

func batchToInterfaces(ids []int64) []interface{} {
	args := make([]interface{}, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	return args
}

// RestoreEmbeddingSpace reverts the store to the snapshot: documents,
// FTS content, chunks, fast fields, and the embedding profile row, in one
// transaction, followed by a vector-index resync. A nil backup is a no-op;
// an empty snapshot (no documents recorded) represents "the old space had
// nothing" and clears everything. The snapshot is consumed: a second restore
// errors instead of silently replaying a stale space.
func (s *Store) RestoreEmbeddingSpace(ctx context.Context, backup *EmbeddingSpaceBackup) error {
	if backup == nil {
		return nil
	}
	if backup.consumed {
		return errors.New("embedding space backup already consumed (restored or discarded)")
	}
	defer backup.consume()
	// A missing spool post-backup (external cleanup, a racing sweep in an
	// older build) must fail before any row is touched: replaying zero
	// records would silently clear the corpus.
	if backup.spoolPath != "" {
		if _, err := os.Stat(backup.spoolPath); err != nil {
			return fmt.Errorf("open embedding space backup: %w", err)
		}
	}
	// The restore rewrites chunks wholesale (bypassing purge/Persist); the
	// post-commit full sync re-establishes provenance, and if it fails the
	// graph must not keep certifying the pre-restore DB state.
	s.invalidateVectorGeneration()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin embedding space restore: %w", err)
	}
	defer tx.Rollback()
	if len(backup.documentIDs) == 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM documents`); err != nil {
			return fmt.Errorf("clear documents for restore: %w", err)
		}
	} else {
		// Collect the document IDs absent from the snapshot, then delete them
		// in 500-ID batches: a single NOT IN (...) with one placeholder per
		// document exceeds SQLite's host-parameter limit on large corpora
		// (the same batching convention every other multi-ID store operation
		// follows).
		rows, err := tx.QueryContext(ctx, `SELECT id FROM documents`)
		if err != nil {
			return fmt.Errorf("list documents absent from restore: %w", err)
		}
		var absentIDs []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return fmt.Errorf("scan document id for restore purge: %w", err)
			}
			if _, present := backup.documentIDs[id]; !present {
				absentIDs = append(absentIDs, id)
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("iterate document ids for restore purge: %w", err)
		}
		rows.Close()
		for start := 0; start < len(absentIDs); start += restoreDeleteBatchSize {
			end := start + restoreDeleteBatchSize
			if end > len(absentIDs) {
				end = len(absentIDs)
			}
			batch := absentIDs[start:end]
			query := `DELETE FROM documents WHERE id IN (` + sqlPlaceholders(len(batch)) + `)`
			if _, err := tx.ExecContext(ctx, query, batchToInterfaces(batch)...); err != nil {
				return fmt.Errorf("remove documents absent from restore: %w", err)
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM fast_fields`); err != nil && !strings.Contains(err.Error(), "no such table") {
		return fmt.Errorf("clear fast fields for restore: %w", err)
	}
	if err := s.replayEmbeddingSpool(ctx, tx, backup); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM embedding_profile WHERE id = 1`); err != nil {
		return fmt.Errorf("clear profile for restore: %w", err)
	}
	if p := backup.profile; p != nil {
		if _, err := tx.ExecContext(ctx, `INSERT INTO embedding_profile
			(id, provider_kind, model, dimensions, document_task_prefix, query_task_prefix,
			normalization, fingerprint, created_at, updated_at)
			VALUES (1, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			p.ProviderKind, p.Model, p.Dimensions, p.DocumentTaskPrefix, p.QueryTaskPrefix,
			p.Normalization, p.Fingerprint, p.CreatedAt, p.UpdatedAt); err != nil {
			return fmt.Errorf("restore embedding profile: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit embedding space restore: %w", err)
	}
	if s.vector() != nil {
		if err := s.SyncVectorIndexContext(ctx); err != nil {
			if backup.profile == nil {
				return fmt.Errorf("rebuild vector index after restore: %w", err)
			}
			replacement, replacementErr := replacementVectorIndex(s.vector(), backup.profile)
			if replacementErr != nil {
				return fmt.Errorf("rebuild vector index after restore: %w; create compatible index: %w", err, replacementErr)
			}
			s.SetVectorIndex(replacement)
			if err := s.SyncVectorIndexContext(ctx); err != nil {
				return fmt.Errorf("rebuild compatible vector index after restore: %w", err)
			}
		}
	}
	return nil
}

// replayEmbeddingSpool applies the snapshot records inside the restore
// transaction: document upserts with per-document chunk/FTS clears, chunk
// re-inserts preserving every column, and fast-field re-inserts. The spool
// is only ever read here — writing to a second database inside the main
// transaction would give up SQLite's atomicity guarantee.
func (s *Store) replayEmbeddingSpool(ctx context.Context, tx *sql.Tx, backup *EmbeddingSpaceBackup) error {
	if backup.spoolPath == "" {
		return nil
	}
	f, err := os.Open(backup.spoolPath)
	if err != nil {
		return fmt.Errorf("open embedding space backup: %w", err)
	}
	defer f.Close()
	dec := gob.NewDecoder(bufio.NewReader(f))
	for {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("replay embedding space backup: %w", err)
		}
		var rec spoolRecord
		if err := dec.Decode(&rec); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return fmt.Errorf("read embedding space backup: %w", err)
		}
		switch rec.Kind {
		case spoolKindDocument:
			document := rec.Doc
			if _, err := tx.ExecContext(ctx, `INSERT INTO documents
				(id, collection_id, path, title, content_hash, mtime, line_count, created_at, updated_at,
				 metadata, semantic_fingerprint, semantic_status, semantic_basis, semantic_source_hash)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
				ON CONFLICT(id) DO UPDATE SET collection_id=excluded.collection_id, path=excluded.path,
				 title=excluded.title, content_hash=excluded.content_hash, mtime=excluded.mtime,
				 line_count=excluded.line_count, created_at=excluded.created_at, updated_at=excluded.updated_at,
				 metadata=excluded.metadata, semantic_fingerprint=excluded.semantic_fingerprint,
				 semantic_status=excluded.semantic_status, semantic_basis=excluded.semantic_basis,
				 semantic_source_hash=excluded.semantic_source_hash`,
				document.DocumentID, document.CollectionID, document.Path, document.Title, document.ContentHash,
				document.Mtime, document.LineCount, document.CreatedAt, document.UpdatedAt, document.Metadata,
				document.SemanticFingerprint, document.SemanticStatus, document.SemanticBasis, document.SemanticSourceHash); err != nil {
				return fmt.Errorf("restore document %d: %w", document.DocumentID, err)
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM chunks WHERE document_id = ?`, document.DocumentID); err != nil {
				return fmt.Errorf("clear chunks for restored document %d: %w", document.DocumentID, err)
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM documents_fts WHERE rowid = ?`, document.DocumentID); err != nil {
				return fmt.Errorf("clear FTS entry for restored document %d: %w", document.DocumentID, err)
			}
			if document.FtsPresent {
				if _, err := tx.ExecContext(ctx, `INSERT INTO documents_fts (rowid, title, content) VALUES (?, ?, ?)`,
					document.DocumentID, document.FtsTitle, document.FtsContent); err != nil {
					return fmt.Errorf("restore FTS entry for document %d: %w", document.DocumentID, err)
				}
			}
		case spoolKindChunk:
			chunk := rec.Chunk
			if _, err := tx.ExecContext(ctx, `INSERT INTO chunks
				(document_id, seq, content, content_zstd, embedding, chunk_type, image_path, start_line, end_line, created_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, chunk.DocumentID, chunk.Seq, chunk.Content, chunk.ContentZstd,
				chunk.Embedding, chunk.ChunkType, chunk.ImagePath, chunk.StartLine, chunk.EndLine, chunk.CreatedAt); err != nil {
				return fmt.Errorf("restore chunk document %d sequence %d: %w", chunk.DocumentID, chunk.Seq, err)
			}
		case spoolKindField:
			field := rec.Field
			if _, err := tx.ExecContext(ctx, `INSERT INTO fast_fields (doc_id, field_name, field_value) VALUES (?, ?, ?)`,
				field.DocID, field.FieldName, field.FieldValue); err != nil {
				return fmt.Errorf("restore fast field %q for document %d: %w", field.FieldName, field.DocID, err)
			}
		default:
			return fmt.Errorf("corrupt embedding space backup: unknown record kind %q", rec.Kind)
		}
	}
}

// sweepEmbeddingSpools removes leftover embedding-backup spool files next to
// the database — dead weight from a crashed reindex, never resurrected. A
// spool owned by a live process (this process's registry, or a pid that
// still exists) is a concurrent backup in flight and is left alone;
// symlinks are removed as links, never followed, and directories are
// never touched. Best effort throughout: a sweep failure must not break
// Open.
func sweepEmbeddingSpools(dbPath string, live *spoolRegistry) {
	dir := filepath.Dir(dbPath)
	prefix := filepath.Base(dbPath) + spoolSuffix
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, prefix) || e.IsDir() {
			continue
		}
		full := filepath.Join(dir, name)
		if live.isOwned(full) || spoolOwnerAlive(name) {
			continue
		}
		info, err := os.Lstat(full)
		if err != nil || info.IsDir() {
			continue
		}
		os.Remove(full)
	}
}

func replacementVectorIndex(current VectorIndex, profile *EmbeddingProfile) (VectorIndex, error) {
	dimension := profile.Dimensions
	if dimension <= 0 {
		return nil, fmt.Errorf("restored embedding profile has invalid dimension %d", dimension)
	}
	switch index := current.(type) {
	case *hnswIndex:
		replacement, err := newHNSWIndex(dimension, index.m, index.efSearch)
		if err != nil {
			return nil, err
		}
		replacement.persistPath = index.persistPath
		replacement.configFingerprint = profile.ComputeFingerprint()
		// A fresh replacement must rewrite the manifest on flush even if
		// no sync runs before close; otherwise the previous profile's
		// manifest lingers on disk until fingerprint mismatch rejects it.
		replacement.dirty = true
		return replacement, nil
	case *linearIndex:
		return newLinearIndex(dimension), nil
	default:
		return nil, fmt.Errorf("unsupported vector index type %T", current)
	}
}
