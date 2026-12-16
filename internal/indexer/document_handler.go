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
	if err := idx.cleanupOrphansAfterScan(run, col, scanIssues, diskPaths, "documents"); err != nil {
		return err
	}

	var indexed, skipped, failed, unsupported int
	failed += len(scanIssues)
	defer func() {
		run.addReport(SyncReport{Indexed: indexed, Skipped: skipped, Unsupported: unsupported, Failed: failed})
	}()

	ext, err := idx.extractorFor(col)
	if err != nil {
		return fmt.Errorf("extractor: %w", err)
	}
	for _, f := range files {
		if err := run.ctx.Err(); err != nil {
			return err
		}
		status, err := idx.syncDocumentFile(run, col, f, ext)
		if err != nil {
			// A document committed before the cancellation still counts
			// as indexed; the error aborts the pass either way.
			if status == docStatusIndexed {
				indexed++
			}
			return err
		}
		switch status {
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

// syncDocumentFile indexes one document and reports its outcome. A
// non-nil error means the run context was cancelled during a per-file
// operation: the caller aborts the pass with it instead of recording a
// spurious per-file failure. The status stays meaningful alongside the
// error: a document committed before the cancellation reports
// docStatusIndexed, and the caller counts it before aborting.
func (idx *Indexer) syncDocumentFile(run *syncRun, col *store.Collection, f source.DocumentFile, ext extractor.Extractor) (docSyncStatus, error) {
	_, unchanged, err := idx.skipUnchanged(run, col, f.Path, f.ContentHash, f.Mtime)
	if err != nil {
		if ctxErr := run.ctx.Err(); ctxErr != nil {
			return docStatusFailed, ctxErr
		}
		run.failFile(f.Path, "persistence", "skip check", err)
		return docStatusFailed, nil
	}
	if unchanged {
		return docStatusSkipped, nil
	}
	if !ext.Supports(f.Path) {
		run.addSyncFailure(f.Path, "unsupported", "extractor does not support file")
		return docStatusUnsupported, nil
	}

	res, err := ext.Extract(run.ctx, f.Path)
	if err != nil {
		if ctxErr := run.ctx.Err(); ctxErr != nil {
			return docStatusFailed, ctxErr
		}
		run.warnf("  WARN: extract %s: %v\n", f.Path, err)
		run.recordFailure(f.Path, "extraction", err)
		return docStatusFailed, nil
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
		if ctxErr := run.ctx.Err(); ctxErr != nil {
			return docStatusFailed, ctxErr
		}
		run.warnf("  WARN: index %s: %v\n", f.Path, err)
		run.recordFailure(f.Path, "persistence", err)
		return docStatusFailed, nil
	}
	if err := idx.recordSemanticSyncState(run, col.Type, docID, fastFields, docChunks); err != nil {
		if ctxErr := run.ctx.Err(); ctxErr != nil {
			// The document is already committed; report it as indexed so
			// the partial report stays truthful, and abort without a WARN
			// for an expected cancellation.
			return docStatusIndexed, ctxErr
		}
		run.warnf("  WARN: record semantic state %s: %v\n", f.Path, err)
	}
	return docStatusIndexed, nil
}
