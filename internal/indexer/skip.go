package indexer

import (
	"database/sql"
	"errors"
	"fmt"

	"github.com/ozgurulukir/seek/internal/store"
)

// skipUnchanged is the single content-hash skip policy shared by every file
// format handler: load the existing document, compare content hashes, and —
// when unchanged — refresh the stored mtime so sync cursors and `collection
// show` report fresh timestamps. It returns the loaded document so callers
// that need the prior state never re-fetch the same row. unchanged is true
// when the file is unchanged and can be skipped; a nil error with a nil
// document and unchanged=false means the file is new and must be re-indexed;
// any other load error is a persistence failure that aborts the sync pass.
func (idx *Indexer) skipUnchanged(run *syncRun, col *store.Collection, path, contentHash string, mtime float64) (*store.Document, bool, error) {
	existing, err := idx.db.GetDocumentContext(run.ctx, col.ID, path)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("load document %s: %w", path, err)
	}
	if existing.ContentHash != contentHash {
		return existing, false, nil
	}
	if existing.Mtime != mtime {
		if err := idx.db.UpdateDocumentMtimeContext(run.ctx, existing.ID, mtime); err != nil {
			return existing, false, fmt.Errorf("update document mtime for %s: %w", path, err)
		}
	}
	return existing, true, nil
}
