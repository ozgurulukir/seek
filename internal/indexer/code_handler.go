package indexer

import (
	"fmt"
	"path/filepath"

	"github.com/ozgurulukir/seek/internal/chunk"
	"github.com/ozgurulukir/seek/internal/source"
	"github.com/ozgurulukir/seek/internal/store"
)

// syncCode owns source-code scanning and the code-specific fast-field policy.
func (idx *Indexer) syncCode(run *syncRun, col *store.Collection) error {
	files, skippedPaths, err := source.ScanCodeWithWarningsContext(run.ctx, col.Path, col.Pattern)
	if err != nil {
		return err
	}
	for _, path := range skippedPaths {
		run.warnf("  WARN: scan skipped %s (unreadable)\n", path)
		run.recordFailure(path, "scan", fmt.Errorf("unreadable path"))
	}
	if len(skippedPaths) == 0 {
		if err := idx.cleanupStaleCodeDocuments(run, col, files); err != nil {
			return fmt.Errorf("cleanup code documents: %w", err)
		}
	} else {
		run.warnf("  WARN: skipping code orphan cleanup due to %d scan issue(s)\n", len(skippedPaths))
	}

	var indexed, skipped, failed int
	failed += len(skippedPaths)
	defer func() { run.addReport(SyncReport{Indexed: indexed, Skipped: skipped, Failed: failed}) }()
	for _, file := range files {
		if err := run.ctx.Err(); err != nil {
			return err
		}
		isSkipped, err := idx.indexCodeFile(run, col, file)
		if err != nil {
			if ctxErr := run.ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			run.warnf("  WARN: %v\n", err)
			run.recordFailure(file.Path, "persistence", err)
			failed++
			continue
		}
		if isSkipped {
			skipped++
		} else {
			indexed++
		}
	}

	run.log.Printf("Code: %d indexed, %d unchanged", indexed, skipped)
	if failed > 0 {
		run.log.Printf(", %d failed", failed)
	}
	run.log.Printf("\n")
	return nil
}

func (idx *Indexer) indexCodeFile(run *syncRun, col *store.Collection, file source.CodeFileInfo) (bool, error) {
	_, unchanged, err := idx.skipUnchanged(run, col, file.Path, file.ContentHash, file.Mtime)
	if err != nil {
		return false, fmt.Errorf("skip check %s: %w", file.Path, err)
	}
	if unchanged {
		return true, nil
	}

	maxSize, overlap := idx.chunkSize()
	codeChunks := toIndexChunks(chunk.ChunkCode(file.Content, file.Language, maxSize, overlap), true)
	native := map[string]string{
		"lang":     file.Language,
		"ext":      file.Extension,
		"filename": filepath.Base(file.Path),
		"rel_path": file.RelativePath,
		"repo":     col.Name,
	}
	_, err = run.writer.UpsertAndReplaceIndex(run.ctx, store.DocumentIndex{
		CollectionID: col.ID,
		Path:         file.Path,
		Title:        file.Title,
		ContentHash:  file.ContentHash,
		Mtime:        file.Mtime,
		LineCount:    file.LineCount,
		FTSContent:   file.Content,
		Chunks:       codeChunks,
		FastFields:   idx.enricher.Enrich(run, col.Type, file.Path, native, codeChunks),
	})
	if err != nil {
		return false, fmt.Errorf("index %s: %w", file.Path, err)
	}
	return false, nil
}
