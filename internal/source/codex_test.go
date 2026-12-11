package source

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseCodexFileLargeJSONLLine(t *testing.T) {
	content := strings.Repeat("x", 2*1024*1024)
	line, err := json.Marshal(map[string]any{
		"type": "response_item",
		"payload": map[string]any{
			"role": "user",
			"content": []map[string]string{{
				"type": "input_text",
				"text": content,
			}},
		},
	})
	if err != nil {
		t.Fatalf("marshal JSONL line: %v", err)
	}

	msgs, _, err := ParseCodexFile(writeTempFile(t, string(line)), 0)
	if err != nil {
		t.Fatalf("ParseCodexFile: %v", err)
	}
	if len(msgs) != 1 || msgs[0].Content != content {
		t.Fatalf("unexpected parsed messages: %d", len(msgs))
	}
}

func TestParseCodexFileUserInputText(t *testing.T) {
	lines := []string{
		`{"type":"session_meta","payload":{"id":"sess-123"}}`,
		`{"type":"response_item","payload":{"role":"user","content":[{"type":"input_text","text":"Hello codex"}]}}`,
	}
	path := writeTempFile(t, strings.Join(lines, "\n"))

	msgs, sessionID, err := ParseCodexFile(path, 0)
	if err != nil {
		t.Fatalf("ParseCodexFile: %v", err)
	}
	if sessionID != "sess-123" {
		t.Errorf("expected sessionID %q, got %q", "sess-123", sessionID)
	}
	if len(msgs) != 1 {
		t.Fatalf("expected 1 message, got %d", len(msgs))
	}
	if msgs[0].Role != "user" {
		t.Errorf("expected role=user, got %q", msgs[0].Role)
	}
	if msgs[0].Content != "Hello codex" {
		t.Errorf("expected content %q, got %q", "Hello codex", msgs[0].Content)
	}
}

func TestParseCodexFileAssistantOutputText(t *testing.T) {
	lines := []string{
		`{"type":"response_item","payload":{"role":"assistant","content":[{"type":"output_text","text":"Here is the answer"}]}}`,
	}
	path := writeTempFile(t, strings.Join(lines, "\n"))

	msgs, _, err := ParseCodexFile(path, 0)
	if err != nil {
		t.Fatalf("ParseCodexFile: %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("expected 1 message, got %d", len(msgs))
	}
	if msgs[0].Role != "assistant" {
		t.Errorf("expected role=assistant, got %q", msgs[0].Role)
	}
	if msgs[0].Content != "Here is the answer" {
		t.Errorf("expected content %q, got %q", "Here is the answer", msgs[0].Content)
	}
}

func TestParseCodexFileMultipleTextBlocks(t *testing.T) {
	lines := []string{
		`{"type":"response_item","payload":{"role":"assistant","content":[{"type":"output_text","text":"First"},{"type":"output_text","text":"Second"}]}}`,
	}
	path := writeTempFile(t, strings.Join(lines, "\n"))

	msgs, _, err := ParseCodexFile(path, 0)
	if err != nil {
		t.Fatalf("ParseCodexFile: %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("expected 1 message, got %d", len(msgs))
	}
	if !strings.Contains(msgs[0].Content, "First") || !strings.Contains(msgs[0].Content, "Second") {
		t.Errorf("expected both text blocks in content, got %q", msgs[0].Content)
	}
}

func TestParseCodexFileMixedConversation(t *testing.T) {
	lines := []string{
		`{"type":"session_meta","payload":{"id":"abc-123"}}`,
		`{"type":"response_item","payload":{"role":"user","content":[{"type":"input_text","text":"Question 1"}]}}`,
		`{"type":"response_item","payload":{"role":"assistant","content":[{"type":"output_text","text":"Answer 1"}]}}`,
		`{"type":"response_item","payload":{"role":"user","content":[{"type":"input_text","text":"Question 2"}]}}`,
	}
	path := writeTempFile(t, strings.Join(lines, "\n"))

	msgs, sessionID, err := ParseCodexFile(path, 0)
	if err != nil {
		t.Fatalf("ParseCodexFile: %v", err)
	}
	if sessionID != "abc-123" {
		t.Errorf("expected sessionID %q, got %q", "abc-123", sessionID)
	}
	if len(msgs) != 3 {
		t.Fatalf("expected 3 messages, got %d", len(msgs))
	}
	wantRoles := []string{"user", "assistant", "user"}
	for i, m := range msgs {
		if m.Role != wantRoles[i] {
			t.Errorf("msg %d: expected role %q, got %q", i, wantRoles[i], m.Role)
		}
	}
}

func TestParseCodexFileFromLine(t *testing.T) {
	lines := []string{
		`{"type":"response_item","payload":{"role":"user","content":[{"type":"input_text","text":"First"}]}}`,
		`{"type":"response_item","payload":{"role":"assistant","content":[{"type":"output_text","text":"Second"}]}}`,
	}
	path := writeTempFile(t, strings.Join(lines, "\n"))

	msgs, _, err := ParseCodexFile(path, 1)
	if err != nil {
		t.Fatalf("ParseCodexFile: %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("expected 1 message (skipping first line), got %d", len(msgs))
	}
	if msgs[0].Role != "assistant" || msgs[0].Content != "Second" {
		t.Errorf("expected assistant/Second, got %q/%q", msgs[0].Role, msgs[0].Content)
	}
}

func TestParseCodexFileSkipsInvalidAndNonText(t *testing.T) {
	lines := []string{
		`not json`,
		`{"type":"other","payload":{}}`,
		`{"type":"response_item","payload":{"role":"system","content":[{"type":"input_text","text":"ignored role"}]}}`,
		`{"type":"response_item","payload":{"role":"user","content":[{"type":"function_call","name":"foo"}]}}`,
		`{"type":"response_item","payload":{"role":"user","content":[{"type":"input_text","text":"Valid message"}]}}`,
	}
	path := writeTempFile(t, strings.Join(lines, "\n"))

	msgs, _, err := ParseCodexFile(path, 0)
	if err != nil {
		t.Fatalf("ParseCodexFile: %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("expected only 1 valid message, got %d", len(msgs))
	}
	if msgs[0].Content != "Valid message" {
		t.Errorf("expected content %q, got %q", "Valid message", msgs[0].Content)
	}
}

func TestParseCodexFileEmptyContentSkipped(t *testing.T) {
	lines := []string{
		`{"type":"response_item","payload":{"role":"user","content":[{"type":"input_text","text":""}]}}`,
	}
	path := writeTempFile(t, strings.Join(lines, "\n"))

	msgs, _, err := ParseCodexFile(path, 0)
	if err != nil {
		t.Fatalf("ParseCodexFile: %v", err)
	}
	if len(msgs) != 0 {
		t.Errorf("expected 0 messages for empty text, got %d", len(msgs))
	}
}

func TestParseCodexFileNonexistent(t *testing.T) {
	_, _, err := ParseCodexFile(filepath.Join(t.TempDir(), "missing.jsonl"), 0)
	if err == nil {
		t.Fatal("expected error for missing file")
	}
}

func TestParseDataURIValid(t *testing.T) {
	// base64 for "hello" = aGVsbG8=
	uri := "data:image/png;base64,aGVsbG8="
	mediaType, data, ok := parseDataURI(uri)
	if !ok {
		t.Fatal("expected parse to succeed")
	}
	if mediaType != "image/png" {
		t.Errorf("expected mediaType image/png, got %q", mediaType)
	}
	if string(data) != "hello" {
		t.Errorf("expected decoded data %q, got %q", "hello", string(data))
	}
}

func TestParseDataURINoPadding(t *testing.T) {
	// base64 for "hi" without padding = aGk
	uri := "data:image/jpeg;base64,aGk"
	mediaType, data, ok := parseDataURI(uri)
	if !ok {
		t.Fatal("expected parse to succeed with raw base64")
	}
	if mediaType != "image/jpeg" {
		t.Errorf("expected mediaType image/jpeg, got %q", mediaType)
	}
	if string(data) != "hi" {
		t.Errorf("expected decoded data %q, got %q", "hi", string(data))
	}
}

func TestParseDataURIInvalid(t *testing.T) {
	tests := []struct {
		name string
		uri  string
	}{
		{"not data uri", "http://example.com/image.png"},
		{"missing semicolon", "data:image/png,iVBOR"},
		{"missing base64 prefix", "data:image/png;raw,iVBOR"},
		{"invalid base64", "data:image/png;base64,!!!notbase64!!!"},
		{"empty", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, ok := parseDataURI(tt.uri)
			if ok {
				t.Errorf("expected parse to fail for %q", tt.uri)
			}
		})
	}
}

func TestParseCodexFileWithImages(t *testing.T) {
	// Redirect HOME (and, on Windows, USERPROFILE — os.UserHomeDir reads
	// %USERPROFILE% there) so image writes go to a temp dir, not the user's
	// real cache.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	// A user message with an input_image using a data URI.
	lines := []string{
		`{"type":"session_meta","payload":{"id":"sess-img-1"}}`,
		`{"type":"response_item","payload":{"role":"user","content":[{"type":"input_text","text":"Here is an image"},{"type":"input_image","image_url":"data:image/png;base64,aGVsbG8="}]}}`,
	}
	path := writeTempFile(t, strings.Join(lines, "\n"))

	msgs, sessionID, _, _, err := ParseCodexFileWithImagesContext(context.Background(), path, 0)
	if err != nil {
		t.Fatalf("ParseCodexFileWithImagesContext: %v", err)
	}
	if sessionID != "sess-img-1" {
		t.Errorf("expected sessionID %q, got %q", "sess-img-1", sessionID)
	}
	if len(msgs) != 1 {
		t.Fatalf("expected 1 message, got %d", len(msgs))
	}
	if !strings.Contains(msgs[0].Content, "Here is an image") {
		t.Errorf("expected text content, got %q", msgs[0].Content)
	}
}

func TestScanCodexFilesNoDirectory(t *testing.T) {
	// Set HOME (and, on Windows, USERPROFILE — os.UserHomeDir reads
	// %USERPROFILE% there) to a temp dir with no .codex — should return empty,
	// no error.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	files, _, err := ScanCodexFiles()
	if err != nil {
		t.Fatalf("ScanCodexFiles: %v", err)
	}
	if len(files) != 0 {
		t.Errorf("expected 0 files, got %d", len(files))
	}
}

func TestParseCodexFileWithImages_EmptyTextWithImages(t *testing.T) {
	// Redirect HOME (and, on Windows, USERPROFILE — os.UserHomeDir reads
	// %USERPROFILE% there) so image writes go to a temp dir, not the user's
	// real cache.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	// A 1x1 PNG data URI (70-byte PNG).
	const pngDataURI = "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg=="

	// A prior text message, followed by a response item whose content is ONLY
	// an image block (no input_text / output_text).
	lines := []string{
		`{"type":"session_meta","payload":{"id":"sess-123"}}`,
		`{"type":"response_item","payload":{"role":"user","content":[{"type":"input_text","text":"Here is a screenshot of my app"}]}}`,
		`{"type":"response_item","payload":{"role":"user","content":[{"type":"input_image","image_url":"` + pngDataURI + `"}]}}`,
	}
	path := writeTempFile(t, strings.Join(lines, "\n"))

	msgs, sessionID, images, _, err := ParseCodexFileWithImagesContext(context.Background(), path, 0)
	if err != nil {
		t.Fatalf("ParseCodexFileWithImagesContext: %v", err)
	}
	if sessionID != "sess-123" {
		t.Errorf("sessionID = %q, want %q", sessionID, "sess-123")
	}

	// An image-only response item must NOT append a new empty message:
	// the result is exactly the single prior text message.
	if len(msgs) != 1 {
		t.Fatalf("expected exactly 1 message (no empty message from image-only item), got %d: %#v", len(msgs), msgs)
	}
	if msgs[0].Role != RoleUser || msgs[0].Content != "Here is a screenshot of my app" {
		t.Errorf("unexpected first message: %#v", msgs[0])
	}

	// The image must be extracted and attached to the prior message:
	// its context is the last message's content (image has no text of its own),
	// Index is 0, and it is persisted into the (temp-HOME) image cache dir.
	if len(images) != 1 {
		t.Fatalf("expected exactly 1 image, got %d", len(images))
	}
	img := images[0]
	wantContext := "Here is a screenshot of my app"
	if img.Context != wantContext {
		t.Errorf("image context = %q, want prior message content %q", img.Context, wantContext)
	}
	if img.Index != 0 {
		t.Errorf("image index = %d, want 0", img.Index)
	}
	if img.MediaType != "image/png" {
		t.Errorf("image media type = %q, want %q", img.MediaType, "image/png")
	}
	if len(img.Data) == 0 || img.Data[0] != 0x89 || img.Data[1] != 'P' {
		t.Errorf("image data is not a PNG: % x", img.Data)
	}
	wantSavedPath := filepath.Join(ImageCacheDir(), "codex-sess-123-0.png")
	if img.SavedPath != wantSavedPath {
		t.Errorf("saved path = %q, want %q", img.SavedPath, wantSavedPath)
	}
	if _, err := os.Stat(img.SavedPath); err != nil {
		t.Errorf("expected saved image at %q: %v", img.SavedPath, err)
	}
}

func TestConversationToText(t *testing.T) {
	tests := []struct {
		name     string
		messages []CodexMessage
		want     string
	}{
		{
			name:     "empty messages",
			messages: []CodexMessage{},
			want:     "",
		},
		{
			name: "single message",
			messages: []CodexMessage{
				{Role: "user", Content: "Hello world"},
			},
			want: "[user]: Hello world\n\n",
		},
		{
			name: "multiple messages",
			messages: []CodexMessage{
				{Role: "user", Content: "What is 2+2?"},
				{Role: "assistant", Content: "4"},
			},
			want: "[user]: What is 2+2?\n\n[assistant]: 4\n\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ConversationToText(tt.messages)
			if got != tt.want {
				t.Errorf("ConversationToText() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestClaudeConversationToText(t *testing.T) {
	tests := []struct {
		name     string
		messages []ClaudeMessage
		want     string
	}{
		{
			name:     "empty messages",
			messages: []ClaudeMessage{},
			want:     "",
		},
		{
			name: "single message",
			messages: []ClaudeMessage{
				{Role: "user", Content: "Explain Go interfaces"},
			},
			want: "[user]: Explain Go interfaces\n\n",
		},
		{
			name: "multiple messages",
			messages: []ClaudeMessage{
				{Role: "user", Content: "Hi Claude"},
				{Role: "assistant", Content: "Hello! How can I help?"},
			},
			want: "[user]: Hi Claude\n\n[assistant]: Hello! How can I help?\n\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ClaudeConversationToText(tt.messages)
			if got != tt.want {
				t.Errorf("ClaudeConversationToText() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestParseCodexFileWithImagesContext(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	const pngDataURI = "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg=="

	lines := []string{
		`{"type":"session_meta","payload":{"id":"sess-ctx-123"}}`,
		`{"type":"response_item","payload":{"role":"user","content":[{"type":"input_text","text":"Line 1 User text"},{"type":"input_image","image_url":"` + pngDataURI + `"}]}}`,
		`{"type":"response_item","payload":{"role":"assistant","content":[{"type":"output_text","text":"Line 2 Assistant text"}]}}`,
	}
	path := writeTempFile(t, strings.Join(lines, "\n"))

	t.Run("success background context", func(t *testing.T) {
		msgs, sessionID, imgs, _, err := ParseCodexFileWithImagesContext(context.Background(), path, 0)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if sessionID != "sess-ctx-123" {
			t.Errorf("sessionID = %q, want %q", sessionID, "sess-ctx-123")
		}
		if len(msgs) != 2 {
			t.Fatalf("expected 2 messages, got %d", len(msgs))
		}
		if len(imgs) != 1 {
			t.Fatalf("expected 1 image, got %d", len(imgs))
		}
	})

	t.Run("canceled context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel() // pre-cancel context

		_, _, _, _, err := ParseCodexFileWithImagesContext(ctx, path, 0)
		if err == nil {
			t.Fatal("expected error for canceled context, got nil")
		}
	})

	t.Run("fromLine offset", func(t *testing.T) {
		// skip session_meta and first line, start from line 2
		msgs, sessionID, imgs, _, err := ParseCodexFileWithImagesContext(context.Background(), path, 2)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		// sessionID should be empty since session_meta was at line 1
		if sessionID != "" {
			t.Errorf("expected empty sessionID when line 1 skipped, got %q", sessionID)
		}
		if len(msgs) != 1 {
			t.Fatalf("expected 1 message when skipping line 1 & 2, got %d", len(msgs))
		}
		if msgs[0].Role != "assistant" || msgs[0].Content != "Line 2 Assistant text" {
			t.Errorf("unexpected message: %#v", msgs[0])
		}
		if len(imgs) != 0 {
			t.Errorf("expected 0 images when skipping image line, got %d", len(imgs))
		}
	})

	t.Run("missing file", func(t *testing.T) {
		_, _, _, _, err := ParseCodexFileWithImagesContext(context.Background(), filepath.Join(t.TempDir(), "nonexistent.jsonl"), 0)
		if err == nil {
			t.Fatal("expected error for missing file, got nil")
		}
	})
}

func TestParseCodexFileWithImagesContext_ReportsURIDrops(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	// Each input_image is an intended image the parser cannot materialize: it
	// must surface as a drop issue naming the reason, and the line number
	// must point at the offending JSONL line. A remote URL is not a malformed
	// data URI and is reported as such: unlike a decode failure it is not
	// something a later re-parse could fix.
	tests := []struct {
		name   string
		url    string
		reason string
	}{
		{"remote url", "https://example.com/pic.png", "image URL is not an inline data URI"},
		{"malformed data uri", "data:image/png;base64,!!!not-base64!!!", "undecodable image data URI"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lines := []string{
				`{"type":"session_meta","payload":{"id":"sess-drop"}}`,
				`{"type":"response_item","payload":{"role":"user","content":[{"type":"input_image","image_url":"` + tt.url + `"}]}}`,
			}
			path := writeTempFile(t, strings.Join(lines, "\n"))

			_, _, images, issues, err := ParseCodexFileWithImagesContext(context.Background(), path, 0)
			if err != nil {
				t.Fatalf("ParseCodexFileWithImagesContext: %v", err)
			}
			if len(images) != 0 {
				t.Fatalf("expected 0 images, got %d", len(images))
			}
			if len(issues) != 1 {
				t.Fatalf("expected 1 drop issue, got %d", len(issues))
			}
			if issues[0].Path != path {
				t.Errorf("issue path = %q, want the transcript path", issues[0].Path)
			}
			if !strings.Contains(issues[0].Err.Error(), "line 2") || !strings.Contains(issues[0].Err.Error(), tt.reason) {
				t.Errorf("issue = %v, want the line number and %q", issues[0].Err, tt.reason)
			}
		})
	}
}

// TestParseCodexFileWithImagesContext_SessionIDCannotEscapeImageCache pins
// the image-cache containment. The session id comes from transcript
// content, so an id shaped like a relative path must degrade to a plain
// filename component instead of steering the saved path — or the
// directories MkdirAll creates — outside the image cache.
func TestParseCodexFileWithImagesContext_SessionIDCannotEscapeImageCache(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	const pngDataURI = "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg=="

	lines := []string{
		`{"type":"session_meta","payload":{"id":"a/../../pw"}}`,
		`{"type":"response_item","payload":{"role":"user","content":[{"type":"input_image","image_url":"` + pngDataURI + `"}]}}`,
	}
	path := writeTempFile(t, strings.Join(lines, "\n"))

	_, _, images, _, err := ParseCodexFileWithImagesContext(context.Background(), path, 0)
	if err != nil {
		t.Fatalf("ParseCodexFileWithImagesContext: %v", err)
	}
	if len(images) != 1 {
		t.Fatalf("expected 1 extracted image, got %d", len(images))
	}
	cacheDir := ImageCacheDir()
	if dir := filepath.Dir(images[0].SavedPath); dir != cacheDir {
		t.Errorf("image saved under %q, want the image cache %q", dir, cacheDir)
	}
	if base := filepath.Base(images[0].SavedPath); base != "codex-a_______-0.png" {
		t.Errorf("image name = %q, want the sanitized session-id prefix", base)
	}
}
