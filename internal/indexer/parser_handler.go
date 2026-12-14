package indexer

import (
	"fmt"
	"strings"
	"time"

	"github.com/ozgurulukir/seek/internal/chunk"
	"github.com/ozgurulukir/seek/internal/source"
	"github.com/ozgurulukir/seek/internal/source/parserdef"
	"github.com/ozgurulukir/seek/internal/store"
)

// syncParserDef owns schema-driven source matching and its session adapter.
// Persistence still goes through the same transactional writer as native
// formats, so parser-specific concerns stop at this file.
func (idx *Indexer) syncParserDef(run *syncRun, col *store.Collection) error {
	if err := run.ctx.Err(); err != nil {
		return err
	}
	definition, err := parserdef.Load(col.ParserName)
	if err != nil {
		return fmt.Errorf("load parser %q: %w", col.ParserName, err)
	}
	src, version, files, err := definition.MatchContext(run.ctx)
	if err != nil {
		return fmt.Errorf("detect source for %q: %w", col.ParserName, err)
	}

	reindex := col.ParserVersion != version.Version
	var since time.Time
	if reindex {
		run.log.Printf("  Parser %q version changed: %d → %d (full reindex)\n", col.ParserName, col.ParserVersion, version.Version)
		if err := idx.reindexParserCollection(run, col); err != nil {
			return fmt.Errorf("reindex: %w", err)
		}
		if err := idx.db.UpdateCollectionParserVersionContext(run.ctx, col.ID, version.Version); err != nil {
			return fmt.Errorf("update parser version: %w", err)
		}
		col.ParserVersion = version.Version
	} else {
		maxMtime, err := idx.db.MaxDocumentMtimeContext(run.ctx, col.ID)
		if err != nil {
			return fmt.Errorf("read parser cursor: %w", err)
		}
		if maxMtime > 0 {
			since = time.UnixMilli(int64(maxMtime))
		}
	}

	sessions, sessionErrors, err := parserdef.SyncSessionsContext(run.ctx, src, version, files, since)
	if err != nil {
		return fmt.Errorf("sync sessions: %w", err)
	}
	incompleteScans := 0
	for _, sessionError := range sessionErrors {
		run.warnf("  WARN: session %s: %v\n", sessionError.SessionID, sessionError.Err)
		run.recordFailure(sessionError.SessionID, "scan", sessionError.Err)
		if sessionError.ScanIncomplete {
			incompleteScans++
		}
	}

	var indexed, skipped, failed int
	defer func() {
		run.addReport(SyncReport{Indexed: indexed, Skipped: skipped, Failed: failed + len(sessionErrors)})
	}()
	seenPaths := make(map[string]bool)
	for _, session := range sessions {
		if err := run.ctx.Err(); err != nil {
			return err
		}
		docPath := session.SrcPath + "#" + session.ID
		seenPaths[docPath] = true
		if session.Messages == nil || len(session.Messages) == 0 {
			skipped++
			continue
		}

		title := session.Title
		if title == "" {
			for _, message := range session.Messages {
				if message.Role == source.RoleUser {
					title = source.Truncate(message.Content, source.TitleMaxLen)
					break
				}
			}
		}
		if title == "" {
			title = session.ID
		}
		text := parserMessagesToText(session.Messages)
		cursorUnix := 0.0
		if !session.Cursor.IsZero() {
			cursorUnix = float64(session.Cursor.UnixMilli())
		}
		maxSize, _ := idx.chunkSize()
		parserChunks := toIndexChunks(chunk.ChunkConversation(text, maxSize), false)
		_, err = run.writer.UpsertAndReplaceIndex(run.ctx, store.DocumentIndex{
			CollectionID: col.ID,
			Path:         docPath,
			Title:        title,
			Mtime:        cursorUnix,
			LineCount:    len(session.Messages),
			FTSContent:   text,
			Chunks:       parserChunks,
			FastFields:   idx.enricher.Enrich(run, col.Type, docPath, session.Metadata, parserChunks),
		})
		if err != nil {
			if ctxErr := run.ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			run.warnf("  WARN: index %s: %v\n", docPath, err)
			run.recordFailure(docPath, "persistence", err)
			failed++
			continue
		}
		indexed++
	}

	// Only a scan that failed to enumerate a whole file/DB makes the seen-path
	// set unreliable. Per-session errors (e.g. JSONL window drift) still leave
	// every session visible, so cleanup must proceed or deleted sessions would
	// linger forever while any file is drifted.
	if incompleteScans == 0 {
		if _, err := idx.safeCleanupOrphans(run, col, seenPaths, "sessions"); err != nil {
			return fmt.Errorf("cleanup sessions: %w", err)
		}
	} else {
		run.warnf("  WARN: skipping orphan cleanup due to %d incomplete scan(s)\n", incompleteScans)
	}
	run.log.Printf("  Synced: %d indexed, %d unchanged", indexed, skipped)
	if failed > 0 || len(sessionErrors) > 0 {
		run.log.Printf(", %d failed", failed+len(sessionErrors))
	}
	run.log.Printf("\n")
	return nil
}

func (idx *Indexer) reindexParserCollection(run *syncRun, col *store.Collection) error {
	_, err := idx.safeCleanupOrphans(run, col, nil, "")
	return err
}

func parserMessagesToText(messages []parserdef.Message) string {
	var builder strings.Builder
	for _, message := range messages {
		fmt.Fprintf(&builder, "[%s]: %s\n\n", message.Role, message.Content)
	}
	return builder.String()
}
