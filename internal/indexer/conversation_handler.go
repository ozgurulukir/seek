package indexer

import (
	"path/filepath"
	"strings"

	"github.com/ozgurulukir/seek/internal/source"
	"github.com/ozgurulukir/seek/internal/store"
)

func (idx *Indexer) syncClaude(run *syncRun, col *store.Collection) error {
	return idx.syncConversation(run, col, func() ([]source.ConversationFile, []source.ScanIssue, error) {
		return source.ScanClaudeFilesContext(run.ctx)
	}, func(path string, fromLine int) (ConversationBatch, error) {
		convID := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
		msgs, imgs, imageIssues, err := source.ParseClaudeFileWithImagesContext(run.ctx, path, fromLine, convID)
		batch := ConversationBatch{SessionID: convID, Images: imgs, ImageIssues: imageIssues}
		if len(msgs) > 0 {
			batch.Text = source.ClaudeConversationToText(msgs)
			for _, msg := range msgs {
				if msg.Role == source.RoleUser {
					batch.Title = source.Truncate(msg.Content, source.TitleMaxLen)
					break
				}
			}
		}
		return batch, err
	}, nil)
}

func (idx *Indexer) syncCodex(run *syncRun, col *store.Collection) error {
	threadNames := source.LoadCodexThreadNamesContext(run.ctx)
	return idx.syncConversation(run, col, func() ([]source.ConversationFile, []source.ScanIssue, error) {
		return source.ScanCodexFilesContext(run.ctx)
	}, func(path string, fromLine int) (ConversationBatch, error) {
		msgs, sessionID, imgs, imageIssues, err := source.ParseCodexFileWithImagesContext(run.ctx, path, fromLine)
		batch := ConversationBatch{SessionID: sessionID, Images: imgs, ImageIssues: imageIssues}
		if len(msgs) > 0 {
			batch.Text = source.ConversationToText(msgs)
			for _, msg := range msgs {
				if msg.Role == source.RoleUser {
					batch.Title = source.Truncate(msg.Content, source.TitleMaxLen)
					break
				}
			}
		}
		return batch, err
	}, func(sessionID, defaultTitle string) string {
		if name, ok := threadNames[sessionID]; ok && name != "" {
			return name
		}
		return defaultTitle
	})
}
