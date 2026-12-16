package indexer

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/ozgurulukir/seek/internal/chunk"
	"github.com/ozgurulukir/seek/internal/source"
	"github.com/ozgurulukir/seek/internal/store"
)

func (idx *Indexer) syncImage(run *syncRun, col *store.Collection) error {
	files, scanIssues, err := source.ScanImagesContext(run.ctx, col.Path)
	if err != nil {
		return err
	}

	diskPaths := make(map[string]bool, len(files))
	for _, f := range files {
		diskPaths[f.Path] = true
	}
	if err := idx.cleanupOrphansAfterScan(run, col, scanIssues, diskPaths, "images"); err != nil {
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

		chunks := []store.IndexChunk{{Seq: 0, Content: f.Name, ChunkType: store.ChunkTypeImage, ImagePath: f.Path}}
		_, err = run.writer.UpsertAndReplaceIndex(run.ctx, store.DocumentIndex{
			CollectionID: col.ID,
			Path:         f.Path,
			Title:        f.Name,
			ContentHash:  f.ContentHash,
			Mtime:        f.Mtime,
			FTSContent:   f.Name,
			Chunks:       chunks,
			FastFields:   idx.enricher.Enrich(run, col.Type, f.Name, nil, chunks),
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

func (idx *Indexer) syncPdf(run *syncRun, col *store.Collection) error {
	files, scanIssues, err := source.ScanPdfsContext(run.ctx, col.Path)
	if err != nil {
		return err
	}

	diskPaths := make(map[string]bool, len(files))
	for _, f := range files {
		diskPaths[f.Path] = true
	}
	if err := idx.cleanupOrphansAfterScan(run, col, scanIssues, diskPaths, "PDFs"); err != nil {
		return err
	}

	var indexed, skipped, failed int
	failed += len(scanIssues)
	defer func() { run.addReport(SyncReport{Indexed: indexed, Skipped: skipped, Failed: failed}) }()

	ext, err := idx.extractorFor(col)
	if err != nil {
		return fmt.Errorf("extractor: %w", err)
	}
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

		res, err := ext.Extract(run.ctx, f.Path)
		if err != nil {
			if ctxErr := run.ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			run.warnf("  WARN: extract %s: %v\n", f.Path, err)
			run.recordFailure(f.Path, "extraction", err)
			failed++
			continue
		}
		run.warnExtraction(f.Path, res)

		pageCount := len(res.Pages)
		var pageText strings.Builder
		var indexChunks []store.IndexChunk
		if pageCount > 0 {
			for _, pg := range res.Pages {
				var cb strings.Builder
				seqStr := strconv.Itoa(pg.Seq + 1)
				length := len("PDF page ") + len(seqStr) + len(" of ") + len(f.Name)
				if pg.Text != "" {
					length += 1 + len(pg.Text)
				}
				cb.Grow(length)
				cb.WriteString("PDF page ")
				cb.WriteString(seqStr)
				cb.WriteString(" of ")
				cb.WriteString(f.Name)
				if pg.Text != "" {
					cb.WriteByte('\n')
					cb.WriteString(pg.Text)
					pageText.WriteString(pg.Text)
					pageText.WriteString("\n")
				}
				indexChunks = append(indexChunks, store.IndexChunk{Seq: pg.Seq, Content: cb.String(), ChunkType: store.ChunkTypeImage, ImagePath: pg.Path})
			}
		} else if res.Content != "" {
			maxSize, overlap := idx.chunkSize()
			indexChunks = toIndexChunks(chunk.ChunkMarkdown(res.Content, maxSize, overlap), false)
			pageText.WriteString(res.Content)
		}

		fastFields := idx.enricher.Enrich(run, col.Type, f.Name, nil, indexChunks)
		docID, err := run.writer.UpsertAndReplaceIndex(run.ctx, store.DocumentIndex{
			CollectionID: col.ID,
			Path:         f.Path,
			Title:        f.Name,
			ContentHash:  f.ContentHash,
			Mtime:        f.Mtime,
			LineCount:    pageCount,
			FTSContent:   pageText.String(),
			Chunks:       indexChunks,
			FastFields:   fastFields,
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
		// The document is committed; count it before recording auxiliary
		// semantic state so a cancellation below cannot undercount the report.
		indexed++
		if err := idx.recordSemanticSyncState(run, col.Type, docID, fastFields, indexChunks); err != nil {
			if ctxErr := run.ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			run.warnf("  WARN: record semantic state %s: %v\n", f.Path, err)
		}

		if pageCount > 0 {
			run.log.Printf("  Indexed %s (%d pages)\n", f.Name, pageCount)
		} else {
			run.log.Printf("  Indexed %s\n", f.Name)
		}
	}

	run.log.Printf("PDFs: %d indexed, %d unchanged", indexed, skipped)
	if failed > 0 {
		run.log.Printf(", %d failed", failed)
	}
	run.log.Printf("\n")
	return nil
}
