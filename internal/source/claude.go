package source

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ozgurulukir/seek/internal/jsonl"
)

// ClaudeMessage represents a parsed message from a Claude Code conversation.
type ClaudeMessage struct {
	Role    string
	Content string
}

// ConversationFile represents a discovered JSONL file (lightweight, no parsing).
type ConversationFile struct {
	Path        string
	Mtime       float64
	ContentHash string
}

// ScanClaudeFiles scans ~/.claude/projects/ for conversation JSONL file paths without parsing them.
func ScanClaudeFiles() ([]ConversationFile, []ScanIssue, error) {
	return ScanClaudeFilesContext(context.Background())
}

func ScanClaudeFilesContext(ctx context.Context) ([]ConversationFile, []ScanIssue, error) {
	home, _ := os.UserHomeDir()
	if home == "" {
		// Without a home directory the default projects dir would resolve to
		// a CWD-relative path — scanning the wrong directory is worse than
		// finding nothing (review 2026-09-17 L17).
		return nil, nil, fmt.Errorf("cannot resolve home directory; pass the Claude projects path explicitly")
	}
	projectsDir := filepath.Join(home, ".claude", "projects")

	if _, err := os.Stat(projectsDir); os.IsNotExist(err) {
		return nil, nil, fmt.Errorf("%w: claude projects directory not found: %s", ErrUnavailable, projectsDir)
	}

	var files []ConversationFile
	var issues []ScanIssue

	err := filepath.Walk(projectsDir, func(path string, info os.FileInfo, walkErr error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if walkErr != nil {
			return fmt.Errorf("walk %s: %w", path, walkErr)
		}
		if info.IsDir() || filepath.Ext(path) != ".jsonl" {
			return nil
		}
		hash, err := hashFileContext(ctx, path)
		if err != nil {
			// One unreadable transcript must not abort the whole collection;
			// report it like other scan failures and keep indexing the rest.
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
		return files, issues, fmt.Errorf("scan Claude conversations: %w", err)
	}
	return files, issues, nil
}

// ParseClaudeFile parses a single Claude JSONL file starting from a line offset.
func ParseClaudeFile(path string, fromLine int) ([]ClaudeMessage, error) {
	return ParseClaudeFileContext(context.Background(), path, fromLine)
}

func ParseClaudeFileContext(ctx context.Context, path string, fromLine int) ([]ClaudeMessage, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var messages []ClaudeMessage
	scanner := jsonl.NewScanner(f)
	lineNum := 0

	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		lineNum++
		if lineNum <= fromLine {
			continue
		}
		line := scanner.Text()
		if strings.TrimSpace(line) == "" {
			continue
		}

		msg, ok := parseClaudeLine(line)
		if ok {
			messages = append(messages, msg)
		}
	}

	return messages, scanner.Err()
}

// ParseClaudeFileWithImagesContext parses a Claude JSONL file and extracts
// messages, images, and the images that had to be dropped (undecodable or
// unsavable) so the caller can surface the partial loss.
func ParseClaudeFileWithImagesContext(ctx context.Context, path string, fromLine int, convID string) ([]ClaudeMessage, []ConversationImage, []ScanIssue, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, nil, err
	}
	defer f.Close()

	var messages []ClaudeMessage
	var images []ConversationImage
	var issues []ScanIssue
	scanner := jsonl.NewScanner(f)
	lineNum := 0
	imgIdx := 0

	// Collect all text messages for context lookup
	var allTexts []string

	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return nil, nil, nil, err
		}
		lineNum++
		if lineNum <= fromLine {
			continue
		}
		line := scanner.Text()
		if strings.TrimSpace(line) == "" {
			continue
		}

		msg, ok := parseClaudeLine(line)
		if ok {
			messages = append(messages, msg)
			allTexts = append(allTexts, msg.Content)
		}

		// Extract images from this line
		lineImages, lineIssues := extractClaudeImages(path, line, lineNum, convID, &imgIdx)
		issues = append(issues, lineIssues...)
		for i := range lineImages {
			// Attach context: nearest text before or after
			if len(allTexts) > 0 {
				lineImages[i].Context = Truncate(allTexts[len(allTexts)-1], ImageContextMaxLen)
			}
			images = append(images, lineImages[i])
		}
	}

	return messages, images, issues, scanner.Err()
}

// extractClaudeImages extracts images from a single JSONL line.
// Claude images appear as:
//   - User messages: {type: RoleUser, message: {role: RoleUser, content: [{type: "image", source: {type: "base64", media_type: "...", data: "..."}}]}}
//   - Assistant messages: {type: RoleAssistant, message: [{type: "image", source: {type: "base64", media_type: "...", data: "..."}}]}
//
// Blocks that were clearly intended as images but cannot be materialized
// (undecodable base64, unsavable file, a source that is not inline base64)
// come back as ScanIssues so the caller can report the partial loss;
// unparseable lines and non-image blocks are filtered silently, matching the
// line-level tolerance.
func extractClaudeImages(path, line string, lineNum int, convID string, imgIdx *int) ([]ConversationImage, []ScanIssue) {
	var raw struct {
		Type    string          `json:"type"`
		Message json.RawMessage `json:"message"`
	}
	if err := json.Unmarshal([]byte(line), &raw); err != nil {
		return nil, nil
	}

	if raw.Type != RoleUser && raw.Type != RoleAssistant {
		return nil, nil
	}

	var contentBlocks []json.RawMessage

	if raw.Type == RoleUser {
		var userMsg struct {
			Content json.RawMessage `json:"content"`
		}
		if err := json.Unmarshal(raw.Message, &userMsg); err != nil {
			return nil, nil
		}
		// content can be a string or array
		var arr []json.RawMessage
		if err := json.Unmarshal(userMsg.Content, &arr); err != nil {
			return nil, nil // string content, no images
		}
		contentBlocks = arr
	} else {
		// Assistant: message is array directly or has content field
		var arr []json.RawMessage
		if err := json.Unmarshal(raw.Message, &arr); err != nil {
			return nil, nil
		}
		contentBlocks = arr
	}

	var images []ConversationImage
	var issues []ScanIssue
	prefix := convID
	if len(prefix) > 8 {
		prefix = prefix[:8]
	}
	prefix = sanitizeImagePrefix(prefix)

	for _, block := range contentBlocks {
		var b struct {
			Type   string `json:"type"`
			Source struct {
				Type      string `json:"type"`
				MediaType string `json:"media_type"`
				Data      string `json:"data"`
			} `json:"source"`
		}
		if err := json.Unmarshal(block, &b); err != nil {
			continue
		}
		if b.Type != "image" {
			continue
		}
		if b.Source.Type != "base64" {
			// A typed source seek cannot read (a URL, a file id) is an image
			// the transcript meant to carry; report it like a failed decode
			// rather than skipping it silently. The codex parser reports the
			// equivalent case, an input_image that is not a data URI.
			if b.Source.Type != "" {
				issues = append(issues, ScanIssue{
					Path: path,
					Err:  fmt.Errorf("line %d: image source %q is not inline base64", lineNum, b.Source.Type),
				})
			}
			continue
		}
		if b.Source.Data == "" {
			continue
		}

		decoded, err := base64.StdEncoding.DecodeString(b.Source.Data)
		if err != nil {
			issues = append(issues, ScanIssue{
				Path: path,
				Err:  fmt.Errorf("line %d: undecodable image base64: %v", lineNum, err),
			})
			continue
		}

		ext := ExtractExtension(b.Source.MediaType)
		savePath := filepath.Join(ImageCacheDir(), fmt.Sprintf("claude-%s-%d.%s", prefix, *imgIdx, ext))

		if err := SaveImage(decoded, b.Source.MediaType, savePath); err != nil {
			issues = append(issues, ScanIssue{
				Path: path,
				Err:  fmt.Errorf("line %d: save image: %v", lineNum, err),
			})
			continue
		}

		images = append(images, ConversationImage{
			Data:      decoded,
			MediaType: b.Source.MediaType,
			Index:     *imgIdx,
			SavedPath: savePath,
		})
		*imgIdx++
	}

	return images, issues
}

func parseClaudeLine(line string) (ClaudeMessage, bool) {
	var raw struct {
		Type    string          `json:"type"`
		Message json.RawMessage `json:"message"`
	}
	if err := json.Unmarshal([]byte(line), &raw); err != nil {
		return ClaudeMessage{}, false
	}

	if raw.Type != RoleUser && raw.Type != RoleAssistant {
		return ClaudeMessage{}, false
	}

	role := raw.Type

	if raw.Type == RoleUser {
		// User message: {message: {role: RoleUser, content: "text" | [{type: "text", text: "..."}]}}
		var userMsg struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		}
		if err := json.Unmarshal(raw.Message, &userMsg); err != nil {
			return ClaudeMessage{}, false
		}
		text := extractTextContent(userMsg.Content)
		if text == "" {
			return ClaudeMessage{}, false
		}
		return ClaudeMessage{Role: role, Content: text}, true
	}

	// Assistant message: {message: [{type: "text", text: "..."}] | "string"}
	text := extractTextContent(raw.Message)
	if text == "" {
		return ClaudeMessage{}, false
	}
	return ClaudeMessage{Role: role, Content: text}, true
}

func extractTextContent(raw json.RawMessage) string {
	// Try as string
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}

	// Try as array of content blocks
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &blocks); err == nil {
		var parts []string
		for _, b := range blocks {
			if b.Type == "text" && b.Text != "" {
				parts = append(parts, b.Text)
			}
		}
		return strings.Join(parts, "\n")
	}

	return ""
}

func Truncate(s string, maxLen int) string {
	// Work in runes to avoid splitting multi-byte UTF-8 characters.
	runes := []rune(s)
	// Take first line if newline is within maxLen runes.
	for i, r := range runes {
		if r == '\n' {
			if i < maxLen {
				return string(runes[:i])
			}
			break
		}
	}
	if len(runes) > maxLen {
		return string(runes[:maxLen]) + "..."
	}
	return string(runes)
}

// CountLines counts the number of lines in a file.
func CountLines(path string) (int, error) {
	return CountLinesContext(context.Background(), path)
}

func CountLinesContext(ctx context.Context, path string) (int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()

	count := 0
	scanner := jsonl.NewScanner(f)
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		count++
	}
	return count, scanner.Err()
}
