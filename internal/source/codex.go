package source

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ozgurulukir/seek/internal/jsonl"
)

type CodexMessage struct {
	Role    string
	Content string
}

// ScanCodexFiles scans ~/.codex/ for conversation JSONL file paths without parsing them.
func ScanCodexFiles() ([]ConversationFile, []ScanIssue, error) {
	return ScanCodexFilesContext(context.Background())
}

func ScanCodexFilesContext(ctx context.Context) ([]ConversationFile, []ScanIssue, error) {
	home, _ := os.UserHomeDir()
	if home == "" {
		// Without a home directory the default session dirs would resolve to
		// CWD-relative paths — scanning the wrong directory is worse than
		// finding nothing (review 2026-09-17 L17).
		return nil, nil, fmt.Errorf("cannot resolve home directory; pass the Codex sessions path explicitly")
	}

	dirs := []string{
		filepath.Join(home, ".codex", "sessions"),
		filepath.Join(home, ".codex", "archived_sessions"),
	}

	var files []ConversationFile
	var issues []ScanIssue

	for _, dir := range dirs {
		if _, err := os.Stat(dir); os.IsNotExist(err) {
			continue
		}
		err := filepath.Walk(dir, func(path string, info os.FileInfo, walkErr error) error {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			if walkErr != nil {
				return fmt.Errorf("walk %s: %w", path, walkErr)
			}
			if info.IsDir() || filepath.Ext(path) != ".jsonl" {
				return nil
			}
			if filepath.Base(path) == "session_index.jsonl" {
				return nil
			}
			hash, err := hashFileContext(ctx, path)
			if err != nil {
				// Keep scanning: a single unreadable JSONL file is a per-file
				// failure, not a reason to abandon the collection.
				issues = append(issues, ScanIssue{Path: path, Err: err})
				return nil
			}
			files = append(files, ConversationFile{
				Path:        path,
				Mtime:       float64(info.ModTime().UnixNano()) / 1e9,
				ContentHash: hash,
			})
			return nil
		})
		if err != nil {
			return files, issues, fmt.Errorf("scan Codex conversations in %s: %w", dir, err)
		}
	}

	return files, issues, nil
}

// LoadCodexThreadNames loads session index for title lookup.
func LoadCodexThreadNames() map[string]string {
	return LoadCodexThreadNamesContext(context.Background())
}

func LoadCodexThreadNamesContext(ctx context.Context) map[string]string {
	home, _ := os.UserHomeDir()
	if home == "" {
		// A CWD-relative session index would silently read the wrong file.
		return nil
	}
	return loadSessionIndexContext(ctx, home)
}

// ParseCodexFile parses a single Codex JSONL file starting from a line offset.
func ParseCodexFile(path string, fromLine int) ([]CodexMessage, string, error) {
	return ParseCodexFileContext(context.Background(), path, fromLine)
}

func ParseCodexFileContext(ctx context.Context, path string, fromLine int) ([]CodexMessage, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, "", err
	}
	defer f.Close()

	var messages []CodexMessage
	var sessionID string

	scanner := jsonl.NewScanner(f)
	lineNum := 0

	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
		lineNum++
		if lineNum <= fromLine {
			continue
		}
		line := scanner.Text()
		if strings.TrimSpace(line) == "" {
			continue
		}

		var raw struct {
			Type    string          `json:"type"`
			Payload json.RawMessage `json:"payload"`
		}
		if err := json.Unmarshal([]byte(line), &raw); err != nil {
			continue
		}

		switch raw.Type {
		case "session_meta":
			var meta struct {
				ID string `json:"id"`
			}
			json.Unmarshal(raw.Payload, &meta)
			sessionID = meta.ID

		case "response_item":
			var item struct {
				Role    string `json:"role"`
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			}
			if err := json.Unmarshal(raw.Payload, &item); err != nil {
				continue
			}
			if item.Role != RoleUser && item.Role != RoleAssistant {
				continue
			}
			var parts []string
			for _, c := range item.Content {
				if (c.Type == "input_text" || c.Type == "output_text") && c.Text != "" {
					parts = append(parts, c.Text)
				}
			}
			if len(parts) > 0 {
				messages = append(messages, CodexMessage{
					Role:    item.Role,
					Content: strings.Join(parts, "\n"),
				})
			}
		}
	}

	return messages, sessionID, scanner.Err()
}

type codexContentBlock struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	ImageURL string `json:"image_url"`
}

// parseCodexSessionMeta extracts the session id from a session_meta line.
// Intentionally best-effort: a malformed or non-object payload yields ""
// rather than failing the whole transcript parse — the session id only
// feeds the SessionID metadata field and the image-filename prefix, so
// transcript text is still fully indexed without it.
func parseCodexSessionMeta(payload json.RawMessage) string {
	var meta struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(payload, &meta)
	return meta.ID
}

// extractCodexImages extracts images from one response item's content
// blocks. Blocks that were clearly intended as images but cannot be
// materialized (unparseable data URI, unsavable file) come back as
// ScanIssues so the caller can report the partial loss.
func extractCodexImages(sessionID string, contentBlocks []codexContentBlock, textParts []string, prevMessages []CodexMessage, imgIdx *int) ([]ConversationImage, []ScanIssue) {
	var images []ConversationImage
	var issues []ScanIssue
	sid := sessionID
	if len(sid) > 8 {
		sid = sid[:8]
	}
	sid = sanitizeImagePrefix(sid)

	for _, c := range contentBlocks {
		if c.Type != "input_image" || c.ImageURL == "" {
			continue
		}

		// Parse data URI: "data:image/png;base64,iVBORw0K..."
		mediaType, decoded, ok := parseDataURI(c.ImageURL)
		if !ok {
			// A URL seek would have to download is not a malformed data URI:
			// name it as such, because unlike a decode failure it is not
			// something a later re-parse can fix.
			reason := "undecodable image data URI"
			if !strings.HasPrefix(c.ImageURL, "data:") {
				reason = "image URL is not an inline data URI"
			}
			issues = append(issues, ScanIssue{Err: errors.New(reason)})
			continue
		}

		ext := ExtractExtension(mediaType)
		savePath := filepath.Join(ImageCacheDir(), fmt.Sprintf("codex-%s-%d.%s", sid, *imgIdx, ext))

		if err := SaveImage(decoded, mediaType, savePath); err != nil {
			issues = append(issues, ScanIssue{
				Err: fmt.Errorf("save image: %v", err),
			})
			continue
		}

		// Context: nearest text from this message
		context := ""
		if len(textParts) > 0 {
			context = Truncate(strings.Join(textParts, " "), ImageContextMaxLen)
		} else if len(prevMessages) > 0 {
			context = Truncate(prevMessages[len(prevMessages)-1].Content, ImageContextMaxLen)
		}

		images = append(images, ConversationImage{
			Data:      decoded,
			MediaType: mediaType,
			Context:   context,
			Index:     *imgIdx,
			SavedPath: savePath,
		})
		(*imgIdx)++
	}
	return images, issues
}

func processCodexResponseItem(payload json.RawMessage, sessionID string, messages []CodexMessage, imgIdx *int) (*CodexMessage, []ConversationImage, []ScanIssue, bool) {
	var item struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(payload, &item); err != nil {
		return nil, nil, nil, false
	}

	var contentBlocks []codexContentBlock
	if err := json.Unmarshal(item.Content, &contentBlocks); err != nil {
		return nil, nil, nil, false
	}

	if item.Role != RoleUser && item.Role != RoleAssistant {
		return nil, nil, nil, false
	}

	var textParts []string
	for _, c := range contentBlocks {
		if (c.Type == "input_text" || c.Type == "output_text") && c.Text != "" {
			textParts = append(textParts, c.Text)
		}
	}

	var msg *CodexMessage
	if len(textParts) > 0 {
		msg = &CodexMessage{
			Role:    item.Role,
			Content: strings.Join(textParts, "\n"),
		}
	}

	var imgs []ConversationImage
	var issues []ScanIssue
	if item.Role == RoleUser {
		imgs, issues = extractCodexImages(sessionID, contentBlocks, textParts, messages, imgIdx)
	}

	return msg, imgs, issues, true
}

// ParseCodexFileWithImagesContext parses a Codex JSONL file and extracts
// messages, the session id, images, and the images that had to be dropped
// (unparseable data URI, unsavable file) so the caller can surface the
// partial loss.
func ParseCodexFileWithImagesContext(ctx context.Context, path string, fromLine int) ([]CodexMessage, string, []ConversationImage, []ScanIssue, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, "", nil, nil, err
	}
	defer f.Close()

	var messages []CodexMessage
	var images []ConversationImage
	var issues []ScanIssue
	var sessionID string

	scanner := jsonl.NewScanner(f)
	lineNum := 0
	imgIdx := 0

	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return nil, "", nil, nil, err
		}
		lineNum++
		if lineNum <= fromLine {
			continue
		}
		line := scanner.Text()
		if strings.TrimSpace(line) == "" {
			continue
		}

		var raw struct {
			Type    string          `json:"type"`
			Payload json.RawMessage `json:"payload"`
		}
		if err := json.Unmarshal([]byte(line), &raw); err != nil {
			continue
		}

		switch raw.Type {
		case "session_meta":
			sessionID = parseCodexSessionMeta(raw.Payload)

		case "response_item":
			msg, extractedImgs, extractedIssues, ok := processCodexResponseItem(raw.Payload, sessionID, messages, &imgIdx)
			if !ok {
				continue
			}
			if msg != nil {
				messages = append(messages, *msg)
			}
			if len(extractedImgs) > 0 {
				images = append(images, extractedImgs...)
			}
			for _, issue := range extractedIssues {
				issues = append(issues, ScanIssue{
					Path: path,
					Err:  fmt.Errorf("line %d: %v", lineNum, issue.Err),
				})
			}
		}
	}

	return messages, sessionID, images, issues, scanner.Err()
}

// parseDataURI parses "data:image/png;base64,..." and returns mediaType, decoded bytes, and ok.
func parseDataURI(uri string) (string, []byte, bool) {
	if !strings.HasPrefix(uri, "data:") {
		return "", nil, false
	}
	// data:image/png;base64,iVBORw0K...
	rest := uri[5:]
	semicolonIdx := strings.Index(rest, ";")
	if semicolonIdx < 0 {
		return "", nil, false
	}
	mediaType := rest[:semicolonIdx]
	rest = rest[semicolonIdx+1:]

	if !strings.HasPrefix(rest, "base64,") {
		return "", nil, false
	}
	b64Data := rest[7:]

	decoded, err := base64.StdEncoding.DecodeString(b64Data)
	if err != nil {
		// Try RawStdEncoding (no padding)
		decoded, err = base64.RawStdEncoding.DecodeString(b64Data)
		if err != nil {
			return "", nil, false
		}
	}

	return mediaType, decoded, true
}

func loadSessionIndex(home string) map[string]string {
	return loadSessionIndexContext(context.Background(), home)
}

func loadSessionIndexContext(ctx context.Context, home string) map[string]string {
	indexPath := filepath.Join(home, ".codex", "sessions", "session_index.jsonl")
	f, err := os.Open(indexPath)
	if err != nil {
		return nil
	}
	defer f.Close()

	names := make(map[string]string)
	scanner := jsonl.NewScanner(f)
	for scanner.Scan() {
		if ctx.Err() != nil {
			return names
		}
		var entry struct {
			ID         string `json:"id"`
			ThreadName string `json:"thread_name"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &entry); err == nil && entry.ID != "" {
			names[entry.ID] = entry.ThreadName
		}
	}
	return names
}

// ConversationToText formats messages into a readable text.
func ConversationToText(messages []CodexMessage) string {
	var b strings.Builder
	for _, m := range messages {
		fmt.Fprintf(&b, "[%s]: %s\n\n", m.Role, m.Content)
	}
	return b.String()
}

// ClaudeConversationToText formats Claude messages into readable text.
func ClaudeConversationToText(messages []ClaudeMessage) string {
	var b strings.Builder
	for _, m := range messages {
		fmt.Fprintf(&b, "[%s]: %s\n\n", m.Role, m.Content)
	}
	return b.String()
}
