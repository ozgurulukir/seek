package indexer

import (
	"github.com/ozgurulukir/seek/internal/chunk"
	"github.com/ozgurulukir/seek/internal/source"
	"github.com/ozgurulukir/seek/internal/store"
)

func (idx *Indexer) syncMarkdown(run *syncRun, col *store.Collection) error {
	files, scanIssues, err := source.ScanMarkdownContext(run.ctx, col.Path, col.Pattern)
	if err != nil {
		return err
	}

	diskPaths := make(map[string]bool, len(files))
	for _, f := range files {
		diskPaths[f.Path] = true
	}
	if err := idx.cleanupOrphansAfterScan(run, col, scanIssues, diskPaths, "markdown documents"); err != nil {
		return err
	}

	var indexed, skipped, failed int
	failed += len(scanIssues)
	defer func() { run.addReport(SyncReport{Indexed: indexed, Skipped: skipped, Failed: failed}) }()
	for _, f := range files {
		if err := run.ctx.Err(); err != nil {
			return err
		}
		_, unchanged, err := idx.skipUnchanged(run, col, f.Path, f.ContentHash, f.Mtime)
		if err != nil {
			if ctxErr := run.ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			run.failFile(f.Path, "persistence", "skip check", err)
			failed++
			continue
		}
		if unchanged {
			skipped++
			continue
		}

		maxSize, overlap := idx.chunkSize()
		mdChunks := toIndexChunks(chunk.ChunkMarkdown(f.Content, maxSize, overlap), true)
		_, err = run.writer.UpsertAndReplaceIndex(run.ctx, store.DocumentIndex{
			CollectionID: col.ID,
			Path:         f.Path,
			Title:        f.Title,
			ContentHash:  f.ContentHash,
			Mtime:        f.Mtime,
			LineCount:    f.LineCount,
			FTSContent:   f.Content,
			Chunks:       mdChunks,
			FastFields:   idx.enricher.Enrich(run, col.Type, f.Path, f.Metadata, mdChunks),
		})
		if err != nil {
			if ctxErr := run.ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			run.warnf("  WARN: index %s: %v\n", f.Path, err)
			run.recordFailure(f.Path, "persistence", err)
			failed++
			continue
		}
		indexed++
	}

	run.log.Printf("  Synced: %d indexed, %d unchanged", indexed, skipped)
	if failed > 0 {
		run.log.Printf(", %d failed", failed)
	}
	run.log.Printf("\n")
	return nil
}
