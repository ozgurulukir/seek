package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/ozgurulukir/seek/internal/agenthooks"
	"github.com/ozgurulukir/seek/internal/app"
	"github.com/ozgurulukir/seek/internal/config"
	"github.com/ozgurulukir/seek/internal/pipeline"
)

type EmbedCmd struct {
	Type     string `help:"Embed only chunks from collections of this type"`
	Force    bool   `short:"f" help:"Force re-embed all chunks"`
	Batch    bool   `short:"b" help:"Force the async provider batch (Files + Batch API); requires a provider that supports it"`
	Realtime bool   `short:"r" help:"Force the realtime request batch (synchronous, immediate)"`
	NoLock   bool   `hidden:""`
}

func (c *EmbedCmd) Run(cfg *config.AppConfig) (err error) {
	if c.NoLock && os.Getenv(agenthooks.LockEnv) != "1" {
		return fmt.Errorf("--no-lock is reserved for internal hook execution")
	}
	ctx, stop := commandContext()
	defer stop()
	if !c.NoLock {
		lockCtx, cancel := context.WithTimeout(ctx, agenthooks.WriterLockTimeout)
		defer cancel()
		lock, err := agenthooks.AcquireWriterLock(lockCtx, agenthooks.WriterLockPath(cfg))
		if err != nil {
			return fmt.Errorf("acquire writer lock: %w", err)
		}
		defer lock.Close()
	}
	runtime, err := app.Open(cfg)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := runtime.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
	}()
	for _, warning := range runtime.Warnings {
		fmt.Fprintf(os.Stderr, "WARN: %s\n", warning)
	}

	// M4: the full embed pass lives in internal/pipeline so `seek sync` and
	// stop hooks can run it in-process. This command is a thin wrapper.
	return runtime.Pipeline.EmbedPendingContext(ctx, pipeline.Options{
		Force:       c.Force,
		Realtime:    c.Realtime,
		Batch:       c.Batch,
		Type:        c.Type,
		VectorIndex: true,
	}, pipeline.NewStdoutLogger(os.Stderr))
}
