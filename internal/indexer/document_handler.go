package indexer

import (
	"fmt"
	"strings"

	"github.com/ozgurulukir/seek/internal/chunk"
	"github.com/ozgurulukir/seek/internal/extractor"
	"github.com/ozgurulukir/seek/internal/source"
	"github.com/ozgurulukir/seek/internal/store"
)

// syncDocuments owns the rich-document handler: scan, extractor capability
// checks, and the shared transactional writer remain behind this format seam.
func (idx *Indexer) syncDocuments(run *syncRun, col *store.Collection) error {
	files, scanIssues, err := source.ScanDocumentsContext(run.ctx, col.Path)
	if err != nil {
		return err
	}
	diskPaths := make(map[string]bool, len(files))
	for _, f := range files {
		diskPaths[f.Path] = true
	}
	if len(scanIssues) == 0 {
		if _, err := idx.safeCleanupOrphans(run, col, diskPaths, "documents"); err != nil {
			return fmt.Errorf("cleanup documents: %w", err)
		}
	} else {
		for _, issue := range scanIssues {
			run.warnf("  WARN: scan %s: %v\n", issue.Path, issue.Err)
			run.recordFailure(issue.Path, "scan", issue.Err)
		}
	}

	ext, err := idx.extractorFor(col)
	if err != nil {
		return fmt.Errorf("extractor: %w", err)
	}
	var indexed, skipped, failed, unsupported int
	failed += len(scanIssues)
	for _, f := range files {
		if err := run.ctx.Err(); err != nil {
			return err
		}
		switch status := idx.syncDocumentFile(run, col, f, ext); status {
		case docStatusSkipped:
			skipped++
		case docStatusUnsupported:
			unsupported++
		case docStatusFailed:
			failed++
		case docStatusIndexed:
			indexed++
		}
	}

	run.addReport(SyncReport{Indexed: indexed, Skipped: skipped, Unsupported: unsupported, Failed: failed})
	run.log.Printf("Documents: %d indexed, %d unchanged", indexed, skipped)
	if unsupported > 0 {
		run.log.Printf(", %d unsupported", unsupported)
	}
	if failed > 0 {
		run.log.Printf(", %d failed", failed)
	}
	run.log.Printf("\n")
	return nil
}

type docSyncStatus int

const (
	docStatusIndexed docSyncStatus = iota
	docStatusSkipped
	docStatusUnsupported
	docStatusFailed
)

func (idx *Indexer) syncDocumentFile(run *syncRun, col *store.Collection, f source.DocumentFile, ext extractor.Extractor) docSyncStatus {
	_, unchanged, err := idx.skipUnchanged(run, col, f.Path, f.ContentHash, f.Mtime)
	if err != nil {
		run.failFile(f.Path, "persistence", "skip check", err)
		return docStatusFailed
	}
	if unchanged {
		return docStatusSkipped
	}
	if !ext.Supports(f.Path) {
		run.addSyncFailure(f.Path, "unsupported", "extractor does not support file")
		return docStatusUnsupported
	}

	res, err := ext.Extract(run.ctx, f.Path)
	if err != nil {
		run.warnf("  WARN: extract %s: %v\n", f.Path, err)
		run.recordFailure(f.Path, "extraction", err)
		return docStatusFailed
	}
	run.warnExtraction(f.Path, res)
	lineCount := strings.Count(res.Content, "\n") + 1
	maxSize, overlap := idx.chunkSize()
	docChunks := toIndexChunks(chunk.ChunkMarkdown(res.Content, maxSize, overlap), true)
	fastFields := idx.enricher.Enrich(run, col.Type, f.Path, nil, docChunks)
	docID, err := run.writer.UpsertAndReplaceIndex(run.ctx, store.DocumentIndex{
		CollectionID: col.ID,
		Path:         f.Path,
		Title:        res.Title,
		ContentHash:  f.ContentHash,
		Mtime:        f.Mtime,
		LineCount:    lineCount,
		FTSContent:   res.Content,
		Chunks:       docChunks,
		FastFields:   fastFields,
	})
	if err != nil {
		run.warnf("  WARN: index %s: %v\n", f.Path, err)
		run.recordFailure(f.Path, "persistence", err)
		return docStatusFailed
	}
	if err := idx.recordSemanticSyncState(run, col.Type, docID, fastFields, docChunks); err != nil {
		run.warnf("  WARN: record semantic state %s: %v\n", f.Path, err)
	}
	return docStatusIndexed
}
