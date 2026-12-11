package indexer

import (
	"context"
	"fmt"

	"github.com/ozgurulukir/seek/internal/store"
)

// HandlerDeps contains the injected dependencies shared by source handlers.
// The per-operation Run carries the context, logger, and writer for exactly
// one sync pass, so a handler cannot silently create a second persistence
// path or outlive its caller's context.
type HandlerDeps struct {
	Indexer *Indexer
	Run     *syncRun
}

// SourceHandler is the typed dispatch boundary for one collection format.
// Context is explicit so handlers cannot accidentally fall back to a process-
// global background context when invoked by a command or hook.
type SourceHandler interface {
	Sync(context.Context, *HandlerDeps, *store.Collection) error
}

type sourceHandlerFunc func(context.Context, *HandlerDeps, *store.Collection) error

func (f sourceHandlerFunc) Sync(ctx context.Context, deps *HandlerDeps, col *store.Collection) error {
	return f(ctx, deps, col)
}

func bindSourceHandler(fn func(*Indexer, *syncRun, *store.Collection) error) SourceHandler {
	return sourceHandlerFunc(func(ctx context.Context, deps *HandlerDeps, col *store.Collection) error {
		if deps == nil || deps.Indexer == nil {
			return fmt.Errorf("source handler: missing indexer dependency")
		}
		if deps.Run == nil || deps.Run.writer == nil {
			return fmt.Errorf("source handler: missing writer dependency")
		}
		return fn(deps.Indexer, deps.Run, col)
	})
}

// syncHandlers is the single registration point for per-format sync. The
// map keys mirror the 1:1 format dispatch previously expressed as a switch.
var syncHandlers = map[store.CollectionType]SourceHandler{
	store.CollectionTypeMarkdown:  bindSourceHandler((*Indexer).syncMarkdown),
	store.CollectionTypeClaude:    bindSourceHandler((*Indexer).syncClaude),
	store.CollectionTypeCodex:     bindSourceHandler((*Indexer).syncCodex),
	store.CollectionTypeImages:    bindSourceHandler((*Indexer).syncImage),
	store.CollectionTypePDF:       bindSourceHandler((*Indexer).syncPdf),
	store.CollectionTypeDocuments: bindSourceHandler((*Indexer).syncDocuments),
	store.CollectionTypeCode:      bindSourceHandler((*Indexer).syncCode),
	store.CollectionTypeParser:    bindSourceHandler((*Indexer).syncParserDef),
}
