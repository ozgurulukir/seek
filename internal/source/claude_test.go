package source

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTempFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.jsonl")
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write temp file: %v", err)
	}
	return path
}

func TestParseClaudeFileUserStringContent(t *testing.T) {
	// User message with plain string content.
	lines := []string{
		`{"type":"user","message":{"role":"user","content":"Hello there"}}`,
	}
	path := writeTempFile(t, strings.Join(lines, "\n"))

	msgs, err := ParseClaudeFile(path, 0)
	if err != nil {
		t.Fatalf("ParseClaudeFile: %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("expected 1 message, got %d", len(msgs))
	}
	if msgs[0].Role != "user" {
		t.Errorf("expected role=user, got %q", msgs[0].Role)
	}
	if msgs[0].Content != "Hello there" {
		t.Errorf("expected content %q, got %q", "Hello there", msgs[0].Content)
	}
}

func TestParseClaudeFileUserArrayContent(t *testing.T) {
	// User message with content as an array of blocks.
	lines := []string{
		`{"type":"user","message":{"role":"user","content":[{"type":"text","text":"First block"},{"type":"text","text":"Second block"}]}}`,
	}
	path := writeTempFile(t, strings.Join(lines, "\n"))

	msgs, err := ParseClaudeFile(path, 0)
	if err != nil {
		t.Fatalf("ParseClaudeFile: %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("expected 1 message, got %d", len(msgs))
	}
	if msgs[0].Role != "user" {
		t.Errorf("expected role=user, got %q", msgs[0].Role)
	}
	// extractTextContent joins text blocks with newline.
	if !strings.Contains(msgs[0].Content, "First block") || !strings.Contains(msgs[0].Content, "Second block") {
		t.Errorf("expected both text blocks in content, got %q", msgs[0].Content)
	}
}

func TestParseClaudeFileAssistantStringContent(t *testing.T) {
	// Assistant message with plain string content.
	lines := []string{
		`{"type":"assistant","message":"This is a response"}`,
	}
	path := writeTempFile(t, strings.Join(lines, "\n"))

	msgs, err := ParseClaudeFile(path, 0)
	if err != nil {
		t.Fatalf("ParseClaudeFile: %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("expected 1 message, got %d", len(msgs))
	}
	if msgs[0].Role != "assistant" {
		t.Errorf("expected role=assistant, got %q", msgs[0].Role)
	}
	if msgs[0].Content != "This is a response" {
		t.Errorf("expected content %q, got %q", "This is a response", msgs[0].Content)
	}
}

func TestParseClaudeFileAssistantArrayContent(t *testing.T) {
	// Assistant message with array of blocks.
	lines := []string{
		`{"type":"assistant","message":[{"type":"text","text":"Response part 1"},{"type":"text","text":"Response part 2"}]}`,
	}
	path := writeTempFile(t, strings.Join(lines, "\n"))

	msgs, err := ParseClaudeFile(path, 0)
	if err != nil {
		t.Fatalf("ParseClaudeFile: %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("expected 1 message, got %d", len(msgs))
	}
	if !strings.Contains(msgs[0].Content, "Response part 1") || !strings.Contains(msgs[0].Content, "Response part 2") {
		t.Errorf("expected both parts in content, got %q", msgs[0].Content)
	}
}

func TestParseClaudeFileMixed(t *testing.T) {
	lines := []string{
		`{"type":"user","message":{"role":"user","content":"Question?"}}`,
		`{"type":"assistant","message":"Answer."}`,
		`{"type":"user","message":{"role":"user","content":"Follow up."}}`,
	}
	path := writeTempFile(t, strings.Join(lines, "\n"))

	msgs, err := ParseClaudeFile(path, 0)
	if err != nil {
		t.Fatalf("ParseClaudeFile: %v", err)
	}
	if len(msgs) != 3 {
		t.Fatalf("expected 3 messages, got %d", len(msgs))
	}
	if msgs[0].Role != "user" || msgs[1].Role != "assistant" || msgs[2].Role != "user" {
		t.Errorf("unexpected roles: %q, %q, %q", msgs[0].Role, msgs[1].Role, msgs[2].Role)
	}
}

func TestParseClaudeFileFromLine(t *testing.T) {
	lines := []string{
		`{"type":"user","message":{"role":"user","content":"First"}}`,
		`{"type":"assistant","message":"Second"}`,
		`{"type":"user","message":{"role":"user","content":"Third"}}`,
	}
	path := writeTempFile(t, strings.Join(lines, "\n"))

	// Skip the first line.
	msgs, err := ParseClaudeFile(path, 1)
	if err != nil {
		t.Fatalf("ParseClaudeFile: %v", err)
	}
	if len(msgs) != 2 {
		t.Fatalf("expected 2 messages (skipping first line), got %d", len(msgs))
	}
	if msgs[0].Role != "assistant" || msgs[0].Content != "Second" {
		t.Errorf("expected first message to be assistant/Second, got %q/%q", msgs[0].Role, msgs[0].Content)
	}
}

func TestParseClaudeFileSkipsInvalidLines(t *testing.T) {
	lines := []string{
		`not json at all`,
		`{"type":"other","message":"ignored"}`,
		`{"type":"user","message":{"role":"user","content":"Valid"}}`,
		``, // blank line
	}
	path := writeTempFile(t, strings.Join(lines, "\n"))

	msgs, err := ParseClaudeFile(path, 0)
	if err != nil {
		t.Fatalf("ParseClaudeFile: %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("expected only 1 valid message, got %d", len(msgs))
	}
	if msgs[0].Content != "Valid" {
		t.Errorf("expected content %q, got %q", "Valid", msgs[0].Content)
	}
}

func TestParseClaudeFileEmptyContentSkipped(t *testing.T) {
	// Empty content in message should be skipped.
	lines := []string{
		`{"type":"user","message":{"role":"user","content":""}}`,
		`{"type":"assistant","message":""}`,
	}
	path := writeTempFile(t, strings.Join(lines, "\n"))

	msgs, err := ParseClaudeFile(path, 0)
	if err != nil {
		t.Fatalf("ParseClaudeFile: %v", err)
	}
	if len(msgs) != 0 {
		t.Errorf("expected 0 messages for empty content, got %d", len(msgs))
	}
}

func TestParseClaudeFileNonexistent(t *testing.T) {
	_, err := ParseClaudeFile(filepath.Join(t.TempDir(), "missing.jsonl"), 0)
	if err == nil {
		t.Fatal("expected error for missing file")
	}
}

func TestCountLinesLargeJSONLLine(t *testing.T) {
	path := writeTempFile(t, strings.Repeat("x", 2*1024*1024)+"\n")

	count, err := CountLines(path)
	if err != nil {
		t.Fatalf("CountLines: %v", err)
	}
	if count != 1 {
		t.Errorf("count = %d, want 1", count)
	}
}

func TestParseClaudeFileLargeJSONLLine(t *testing.T) {
	content := strings.Repeat("x", 2*1024*1024)
	line, err := json.Marshal(map[string]any{
		"type": "user",
		"message": map[string]string{
			"role":    "user",
			"content": content,
		},
	})
	if err != nil {
		t.Fatalf("marshal JSONL line: %v", err)
	}

	msgs, err := ParseClaudeFile(writeTempFile(t, string(line)), 0)
	if err != nil {
		t.Fatalf("ParseClaudeFile: %v", err)
	}
	if len(msgs) != 1 || msgs[0].Content != content {
		t.Fatalf("unexpected parsed messages: %d", len(msgs))
	}
}

func TestParseClaudeLineUserString(t *testing.T) {
	line := `{"type":"user","message":{"role":"user","content":"hello"}}`
	msg, ok := parseClaudeLine(line)
	if !ok {
		t.Fatal("expected parse to succeed")
	}
	if msg.Role != "user" || msg.Content != "hello" {
		t.Errorf("unexpected msg: role=%q content=%q", msg.Role, msg.Content)
	}
}

func TestParseClaudeLineUserArray(t *testing.T) {
	line := `{"type":"user","message":{"role":"user","content":[{"type":"text","text":"a"},{"type":"text","text":"b"}]}}`
	msg, ok := parseClaudeLine(line)
	if !ok {
		t.Fatal("expected parse to succeed")
	}
	if !strings.Contains(msg.Content, "a") || !strings.Contains(msg.Content, "b") {
		t.Errorf("unexpected content: %q", msg.Content)
	}
}

func TestParseClaudeLineAssistantString(t *testing.T) {
	line := `{"type":"assistant","message":"answer text"}`
	msg, ok := parseClaudeLine(line)
	if !ok {
		t.Fatal("expected parse to succeed")
	}
	if msg.Role != "assistant" || msg.Content != "answer text" {
		t.Errorf("unexpected msg: role=%q content=%q", msg.Role, msg.Content)
	}
}

func TestParseClaudeLineAssistantArray(t *testing.T) {
	line := `{"type":"assistant","message":[{"type":"text","text":"part1"},{"type":"text","text":"part2"}]}`
	msg, ok := parseClaudeLine(line)
	if !ok {
		t.Fatal("expected parse to succeed")
	}
	if msg.Role != "assistant" {
		t.Errorf("expected role=assistant, got %q", msg.Role)
	}
	if !strings.Contains(msg.Content, "part1") || !strings.Contains(msg.Content, "part2") {
		t.Errorf("unexpected content: %q", msg.Content)
	}
}

func TestParseClaudeLineInvalidJSON(t *testing.T) {
	_, ok := parseClaudeLine("this is not json")
	if ok {
		t.Error("expected parse to fail for invalid JSON")
	}
}

func TestParseClaudeLineWrongType(t *testing.T) {
	_, ok := parseClaudeLine(`{"type":"other","message":"x"}`)
	if ok {
		t.Error("expected parse to fail for non user/assistant type")
	}
}

func TestParseClaudeLineUserNoTextBlock(t *testing.T) {
	// User with content that has no text blocks (e.g., only tool_use).
	line := `{"type":"user","message":{"role":"user","content":[{"type":"tool_use","name":"bash"}]}}`
	_, ok := parseClaudeLine(line)
	if ok {
		t.Error("expected parse to fail when no text content present")
	}
}

func TestExtractTextContentString(t *testing.T) {
	raw, _ := json.Marshal("plain string")
	got := extractTextContent(raw)
	if got != "plain string" {
		t.Errorf("expected %q, got %q", "plain string", got)
	}
}

func TestExtractTextContentArray(t *testing.T) {
	raw := json.RawMessage(`[{"type":"text","text":"one"},{"type":"text","text":"two"}]`)
	got := extractTextContent(raw)
	if !strings.Contains(got, "one") || !strings.Contains(got, "two") {
		t.Errorf("expected both texts, got %q", got)
	}
}

func TestExtractTextContentEmptyArray(t *testing.T) {
	raw := json.RawMessage(`[{"type":"image","source":{"type":"base64"}}]`)
	got := extractTextContent(raw)
	if got != "" {
		t.Errorf("expected empty string, got %q", got)
	}
}

func TestExtractTextContentInvalidJSON(t *testing.T) {
	raw := json.RawMessage(`{not valid`)
	got := extractTextContent(raw)
	if got != "" {
		t.Errorf("expected empty string for invalid JSON, got %q", got)
	}
}

func TestTruncate(t *testing.T) {
	tests := []struct {
		name   string
		input  string
		maxLen int
		want   string
	}{
		{"short", "hello", 10, "hello"},
		{"exact", "hello", 5, "hello"},
		{"long", "hello world", 5, "hello..."},
		{"newline", "first line\nsecond line", 20, "first line"},
		{"empty", "", 10, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Truncate(tt.input, tt.maxLen)
			if got != tt.want {
				t.Errorf("Truncate(%q, %d) = %q, want %q", tt.input, tt.maxLen, got, tt.want)
			}
		})
	}
}

// TestScanClaudeFilesReportsUnreadableTranscript verifies that a transcript
// which cannot be hashed is reported as a per-file issue instead of aborting
// the whole scan (which would leave every other session unindexed).
func TestScanClaudeFilesReportsUnreadableTranscript(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	projects := filepath.Join(home, ".claude", "projects")
	if err := os.MkdirAll(projects, 0o755); err != nil {
		t.Fatal(err)
	}
	good := filepath.Join(projects, "good.jsonl")
	if err := os.WriteFile(good, []byte("{\"role\":\"user\"}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A dangling symlink has a .jsonl name but cannot be read for hashing.
	dangling := filepath.Join(projects, "dangling.jsonl")
	if err := os.Symlink(filepath.Join(home, "missing-target"), dangling); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	files, issues, err := ScanClaudeFiles()
	if err != nil {
		t.Fatalf("ScanClaudeFiles: %v", err)
	}
	if len(files) != 1 || files[0].Path != good || files[0].ContentHash == "" {
		t.Fatalf("files = %v, want the readable transcript with a hash", files)
	}
	if len(issues) != 1 || issues[0].Path != dangling {
		t.Fatalf("issues = %v, want one issue for the unreadable transcript", issues)
	}
}

// Claude image fixtures write into the image cache under HOME, so the tests
// redirect it (and USERPROFILE for Windows) to a temp dir like the codex
// image tests do.
func claudeImageLine(t *testing.T, sourceType, data string) string {
	t.Helper()
	return `{"type":"user","message":{"role":"user","content":[{"type":"text","text":"look at this"},{"type":"image","source":{"type":"` + sourceType + `","media_type":"image/png","data":"` + data + `"}}]}}`
}

func TestParseClaudeFileWithImagesContext_ExtractsAndReports(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	// "aGVsbG8=" decodes to "hello" — not a real PNG, but SaveImage only
	// writes bytes, so it lands in the cache as one extracted image.
	lines := []string{
		claudeImageLine(t, "base64", "aGVsbG8="),
		claudeImageLine(t, "base64", "!!!not-base64!!!"),
	}
	path := writeTempFile(t, strings.Join(lines, "\n"))

	_, images, issues, err := ParseClaudeFileWithImagesContext(context.Background(), path, 0, "conv1234")
	if err != nil {
		t.Fatalf("ParseClaudeFileWithImagesContext: %v", err)
	}
	if len(images) != 1 {
		t.Fatalf("expected 1 extracted image, got %d", len(images))
	}
	if len(issues) != 1 {
		t.Fatalf("expected 1 drop issue, got %d", len(issues))
	}
	if issues[0].Path != path {
		t.Errorf("issue path = %q, want the transcript path", issues[0].Path)
	}
	if !strings.Contains(issues[0].Err.Error(), "line 2") || !strings.Contains(issues[0].Err.Error(), "undecodable image base64") {
		t.Errorf("issue = %v, want the line number and the undecodable-base64 reason", issues[0].Err)
	}
}

func TestParseClaudeFileWithImagesContext_ReportsSaveFailure(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	// Occupy the image-cache path with a file so MkdirAll of the directory
	// below it fails, forcing SaveImage to drop the image.
	cache := filepath.Join(home, ".cache", "seek")
	if err := os.MkdirAll(cache, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cache, "images"), []byte("a file, not a dir"), 0o644); err != nil {
		t.Fatal(err)
	}

	path := writeTempFile(t, claudeImageLine(t, "base64", "aGVsbG8="))
	_, images, issues, err := ParseClaudeFileWithImagesContext(context.Background(), path, 0, "conv1234")
	if err != nil {
		t.Fatalf("ParseClaudeFileWithImagesContext: %v", err)
	}
	if len(images) != 0 {
		t.Fatalf("expected 0 images when saving fails, got %d", len(images))
	}
	if len(issues) != 1 || !strings.Contains(issues[0].Err.Error(), "save image") {
		t.Fatalf("issues = %v, want one save-image drop", issues)
	}
}

func TestParseClaudeFileWithImagesContext_ReportsNonInlineSource(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	// An image block whose source is a URL is an intended image the parser
	// never fetches: like the codex parser's non-data-URI image, it surfaces
	// as a drop issue instead of being skipped silently. A block with no
	// source at all carries nothing to report and stays silent.
	lines := []string{
		claudeImageLine(t, "url", ""),
		`{"type":"user","message":{"role":"user","content":[{"type":"image"}]}}`,
	}
	path := writeTempFile(t, strings.Join(lines, "\n"))

	_, images, issues, err := ParseClaudeFileWithImagesContext(context.Background(), path, 0, "conv1234")
	if err != nil {
		t.Fatalf("ParseClaudeFileWithImagesContext: %v", err)
	}
	if len(images) != 0 {
		t.Fatalf("expected 0 images, got %d", len(images))
	}
	if len(issues) != 1 {
		t.Fatalf("expected 1 drop issue, got %d", len(issues))
	}
	if want := `line 1: image source "url" is not inline base64`; !strings.Contains(issues[0].Err.Error(), want) {
		t.Errorf("issue = %v, want %q", issues[0].Err, want)
	}
}

// TestParseClaudeFileWithImagesContext_ConvIDCannotEscapeImageCache pins the
// image-cache containment. Production callers derive the conversation id
// from the transcript filename, but the parser accepts any id string, so a
// path-shaped id must degrade to a plain filename component instead of
// steering the saved path outside the image cache.
func TestParseClaudeFileWithImagesContext_ConvIDCannotEscapeImageCache(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	lines := []string{claudeImageLine(t, "base64", "aGVsbG8=")}
	path := writeTempFile(t, strings.Join(lines, "\n"))

	_, images, _, err := ParseClaudeFileWithImagesContext(context.Background(), path, 0, "a/../../pw")
	if err != nil {
		t.Fatalf("ParseClaudeFileWithImagesContext: %v", err)
	}
	if len(images) != 1 {
		t.Fatalf("expected 1 extracted image, got %d", len(images))
	}
	cacheDir := ImageCacheDir()
	if dir := filepath.Dir(images[0].SavedPath); dir != cacheDir {
		t.Errorf("image saved under %q, want the image cache %q", dir, cacheDir)
	}
	if base := filepath.Base(images[0].SavedPath); base != "claude-a_______-0.png" {
		t.Errorf("image name = %q, want the sanitized conversation-id prefix", base)
	}
}
