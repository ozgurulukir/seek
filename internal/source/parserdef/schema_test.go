package parserdef

import (
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestValidateRejectsUnknownDriver ensures only supported drivers pass validation.
func TestValidateRejectsUnknownDriver(t *testing.T) {
	def := &ParserDef{
		Format: 1,
		Name:   "test",
		Sources: []SourceSpec{{
			Driver: "postgres",
			Paths:  []string{"~/db"},
			Versions: []VersionSpec{{
				Version:  1,
				Sessions: SessionsSpec{Query: "SELECT 1", ID: "id"},
				Messages: MessagesSpec{Query: "SELECT 'u' AS role, 'hi' AS content", Role: "role", Content: "content"},
			}},
		}},
	}
	err := def.Validate()
	if err == nil {
		t.Fatal("expected error for unknown driver, got nil")
	}
}

// TestValidateRejectsNonSelectQuery ensures the SELECT-only guard works.
func TestValidateRejectsNonSelectQuery(t *testing.T) {
	def := &ParserDef{
		Format: 1,
		Name:   "test",
		Sources: []SourceSpec{{
			Driver: "sqlite",
			Paths:  []string{"~/db"},
			Versions: []VersionSpec{{
				Version:  1,
				Sessions: SessionsSpec{Query: "DELETE FROM session", ID: "id"},
				Messages: MessagesSpec{Query: "SELECT 1", Role: "role", Content: "content"},
			}},
		}},
	}
	err := def.Validate()
	if err == nil {
		t.Fatal("expected error for non-SELECT query, got nil")
	}
}

// TestValidateRejectsUnknownCursorFormat ensures cursor_format is checked.
func TestValidateRejectsUnknownCursorFormat(t *testing.T) {
	def := &ParserDef{
		Format: 1,
		Name:   "test",
		Sources: []SourceSpec{{
			Driver: "sqlite",
			Paths:  []string{"~/db"},
			Versions: []VersionSpec{{
				Version: 1,
				Sessions: SessionsSpec{
					Query:        "SELECT id, ts FROM s",
					ID:           "id",
					Cursor:       "ts",
					CursorFormat: "iso8601", // unsupported
				},
				Messages: MessagesSpec{Query: "SELECT 1", Role: "role", Content: "content"},
			}},
		}},
	}
	err := def.Validate()
	if err == nil {
		t.Fatal("expected error for unknown cursor_format, got nil")
	}
}

// TestValidateRejectsInlineWithoutData ensures inline mode requires sessions.data.
func TestValidateRejectsInlineWithoutData(t *testing.T) {
	def := &ParserDef{
		Format: 1,
		Name:   "test",
		Sources: []SourceSpec{{
			Driver: "sqlite",
			Paths:  []string{"~/db"},
			Versions: []VersionSpec{{
				Version:  1,
				Sessions: SessionsSpec{Query: "SELECT id FROM s", ID: "id"},
				Messages: MessagesSpec{Inline: true, Items: "messages"},
			}},
		}},
	}
	err := def.Validate()
	if err == nil {
		t.Fatal("expected error for inline without sessions.data, got nil")
	}
}

// TestValidateRejectsUnknownMetadataField ensures only known metadata fields are allowed.
func TestValidateRejectsUnknownMetadataField(t *testing.T) {
	def := &ParserDef{
		Format: 1,
		Name:   "test",
		Sources: []SourceSpec{{
			Driver: "sqlite",
			Paths:  []string{"~/db"},
			Versions: []VersionSpec{{
				Version: 1,
				Sessions: SessionsSpec{
					Query:    "SELECT id FROM s",
					ID:       "id",
					Metadata: map[string]string{"unknown_field": "col"},
				},
				Messages: MessagesSpec{Query: "SELECT 1", Role: "role", Content: "content"},
			}},
		}},
	}
	err := def.Validate()
	if err == nil {
		t.Fatal("expected error for unknown metadata field, got nil")
	}
}

// TestValidateAcceptsValidSchema ensures a well-formed schema passes.
func TestValidateAcceptsValidSchema(t *testing.T) {
	def := &ParserDef{
		Format: 1,
		Name:   "test",
		Sources: []SourceSpec{{
			Driver: "sqlite",
			Paths:  []string{"~/db"},
			Versions: []VersionSpec{{
				Version: 1,
				Sessions: SessionsSpec{
					Query:        "SELECT id, title, dir, ts FROM s",
					ID:           "id",
					Title:        "title",
					Cursor:       "ts",
					CursorFormat: "epoch_ms",
					Metadata:     map[string]string{"workspace": "dir"},
				},
				Messages: MessagesSpec{Query: "SELECT 'u' AS role, 'hi' AS content", Role: "role", Content: "content"},
			}},
		}},
	}
	if err := def.Validate(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

// TestLoadEmbeddedSchema ensures the embedded opencode schema loads and validates.
func TestLoadEmbeddedSchema(t *testing.T) {
	def, err := Load("opencode")
	if err != nil {
		t.Fatalf("Load opencode: %v", err)
	}
	if def.Name != "opencode" {
		t.Errorf("Name = %q, want opencode", def.Name)
	}
	if def.Format != 1 {
		t.Errorf("Format = %d, want 1", def.Format)
	}
	if len(def.Sources) == 0 {
		t.Fatal("no sources")
	}
}

// TestLoadUnknownSchema ensures unknown schemas fail fast.
func TestLoadUnknownSchema(t *testing.T) {
	_, err := Load("nonexistent-parser-xyz")
	if err == nil {
		t.Fatal("expected error for unknown schema, got nil")
	}
}

// TestLoadUserOverride ensures a user override takes precedence over the embedded schema.
func TestLoadUserOverride(t *testing.T) {
	// Set up a temp HOME so parserOverrideDir points there.
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	t.Setenv("USERPROFILE", tmpHome)

	// Write a user override for "opencode" with a different description.
	overrideDir := filepath.Join(tmpHome, ".config", "seek", "parsers")
	if err := os.MkdirAll(overrideDir, 0755); err != nil {
		t.Fatal(err)
	}
	overrideContent := []byte(`
format: 1
name: opencode
description: OVERRIDE VERSION
sources:
  - driver: sqlite
    paths: ["~/test.db"]
    versions:
      - version: 1
        sessions:
          query: SELECT id FROM s
          id: id
        messages:
          query: SELECT 'u' AS role, 'hi' AS content
          role: role
          content: content
`)
	if err := os.WriteFile(filepath.Join(overrideDir, "opencode.yaml"), overrideContent, 0644); err != nil {
		t.Fatal(err)
	}

	def, err := Load("opencode")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if def.Description != "OVERRIDE VERSION" {
		t.Errorf("Description = %q, want OVERRIDE VERSION", def.Description)
	}
}

// TestListReturnsSchemas ensures List returns at least the embedded opencode schema.
func TestListReturnsSchemas(t *testing.T) {
	defs, err := List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	found := false
	for _, d := range defs {
		if d.Name == "opencode" {
			found = true
			if !d.Embedded {
				t.Error("opencode should be marked embedded")
			}
		}
	}
	if !found {
		t.Fatal("opencode schema not found in List()")
	}
}

// TestValidateSelectOnly handles SQL comments and whitespace.
func TestValidateSelectOnly(t *testing.T) {
	tests := []struct {
		name    string
		query   string
		wantErr bool
	}{
		{"plain select", "SELECT 1", false},
		{"leading whitespace", "   SELECT 1", false},
		{"newline", "\nSELECT 1", false},
		{"line comment", "-- comment\nSELECT 1", false},
		{"block comment", "/* hi */ SELECT 1", false},
		{"delete", "DELETE FROM t", true},
		{"insert", "INSERT INTO t VALUES(1)", true},
		{"drop", "DROP TABLE t", true},
		{"empty", "", true},
		{"only comment", "-- nothing", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateSelectOnly("field", tt.query)
			if (err != nil) != tt.wantErr {
				t.Errorf("validateSelectOnly(%q) err=%v, wantErr=%v", tt.query, err, tt.wantErr)
			}
		})
	}
}

// TestListWithBrokenOverride verifies that a broken user override file sets Override: false and Def: nil.
func TestListWithBrokenOverride(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	t.Setenv("USERPROFILE", tmpHome)

	overrideDir := filepath.Join(tmpHome, ".config", "seek", "parsers")
	if err := os.MkdirAll(overrideDir, 0755); err != nil {
		t.Fatal(err)
	}
	invalidYaml := []byte(`invalid_yaml: [`)
	if err := os.WriteFile(filepath.Join(overrideDir, "opencode.yaml"), invalidYaml, 0644); err != nil {
		t.Fatal(err)
	}

	defs, err := List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}

	for _, d := range defs {
		if d.Name == "opencode" {
			if d.Override {
				t.Errorf("opencode should have Override=false when override is broken")
			}
			if d.Def != nil {
				t.Errorf("opencode should have Def=nil when override is broken")
			}
		}
	}
}

// captureStderr redirects os.Stderr into a pipe so WARN assertions can read
// what the loader printed. The returned func drains and returns the output.
func captureStderr(t *testing.T) func() string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = w
	t.Cleanup(func() {
		os.Stderr = old
		r.Close()
	})
	return func() string {
		w.Close()
		out, _ := io.ReadAll(r)
		return string(out)
	}
}

// TestLoadUnreadableOverrideWarnsAndFallsBack pins the WARN convention on
// the sync path: an override that exists but cannot be read must not
// silently masquerade as the embedded schema — the loader warns and falls
// back. A missing override stays silent.
func TestLoadUnreadableOverrideWarnsAndFallsBack(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	t.Setenv("USERPROFILE", tmpHome)

	// An override path that is a directory: os.ReadFile fails with EISDIR,
	// deterministically, without depending on permission-bit semantics.
	overrideDir := filepath.Join(tmpHome, ".config", "seek", "parsers")
	if err := os.MkdirAll(filepath.Join(overrideDir, "opencode.yaml"), 0o755); err != nil {
		t.Fatal(err)
	}

	drain := captureStderr(t)
	def, err := Load("opencode")
	if err != nil {
		t.Fatalf("Load must fall back to the embedded schema: %v", err)
	}
	if def.Name != "opencode" {
		t.Errorf("Name = %q, want the embedded opencode schema", def.Name)
	}
	got := drain()
	if runtime.GOOS == "windows" {
		// Windows swallows the directory-read failure differently; the
		// fallback above is the contract pinned here.
		if def == nil {
			t.Fatal("Load returned no schema")
		}
		return
	}
	if !strings.Contains(got, "WARN: parser override") || !strings.Contains(got, "using embedded schema") {
		t.Fatalf("unreadable override was not warned: %q", got)
	}
}

// TestLoadMissingOverrideStaysSilent pins the silent side of the convention:
// the normal no-override case must not produce a WARN.
func TestLoadMissingOverrideStaysSilent(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	t.Setenv("USERPROFILE", tmpHome)

	drain := captureStderr(t)
	if _, err := Load("opencode"); err != nil {
		t.Fatalf("Load embedded: %v", err)
	}
	if got := drain(); got != "" {
		t.Fatalf("missing override produced output: %q", got)
	}
}

// TestListWithUnreadableOverrideDirWarns pins the List-side WARN: an
// unreadable override directory must not silently hide every user override.
func TestListWithUnreadableOverrideDirWarns(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	t.Setenv("USERPROFILE", tmpHome)

	// The override "directory" is a file, so ReadDir fails with ENOTDIR.
	// On Windows that error also satisfies fs.ErrNotExist (ENOTDIR is
	// ERROR_PATH_NOT_FOUND there); the loader must still warn.
	overrideParent := filepath.Join(tmpHome, ".config", "seek")
	if err := os.MkdirAll(overrideParent, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(overrideParent, "parsers"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	drain := captureStderr(t)
	defs, err := List()
	if err != nil {
		t.Fatalf("List must still serve embedded schemas: %v", err)
	}
	if len(defs) == 0 {
		t.Fatal("List returned no embedded schemas")
	}
	got := drain()
	// One root cause (the shadowed dir) must warn exactly once — the
	// directory WARN — not once per embedded schema on top of it.
	if n := strings.Count(got, "WARN: parser override"); n != 1 {
		t.Fatalf("shadowed override dir warned %d times, want exactly 1: %q", n, got)
	}
	if runtime.GOOS != "windows" && !strings.Contains(got, "skipping user overrides") {
		t.Fatalf("unreadable override dir was not warned: %q", got)
	}
}

// TestListWithUnreadableOverrideFileWarnsOnce pins the per-file side of
// the dedup: in a real override directory, one genuinely unreadable
// override file still warns (naming that file) and falls back to its
// embedded schema, while the other schemas stay silent.
func TestListWithUnreadableOverrideFileWarnsOnce(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	t.Setenv("USERPROFILE", tmpHome)

	// An override path that is a directory: os.ReadFile fails with EISDIR.
	overrideDir := filepath.Join(tmpHome, ".config", "seek", "parsers")
	if err := os.MkdirAll(filepath.Join(overrideDir, "opencode.yaml"), 0o755); err != nil {
		t.Fatal(err)
	}

	drain := captureStderr(t)
	defs, err := List()
	if err != nil {
		t.Fatalf("List must still serve embedded schemas: %v", err)
	}
	var found *LoadedDef
	for i := range defs {
		if defs[i].Name == "opencode" {
			found = &defs[i]
		}
	}
	if found == nil || !found.Embedded || found.Override || found.Def == nil {
		t.Fatalf("opencode = %+v, want the embedded schema after fallback", found)
	}
	got := drain()
	if runtime.GOOS == "windows" {
		// Windows swallows the directory-read failure differently; the
		// fallback above is the contract pinned here.
		return
	}
	if n := strings.Count(got, "WARN: parser override"); n != 1 {
		t.Fatalf("unreadable override file warned %d times, want exactly 1: %q", n, got)
	}
	if !strings.Contains(got, "opencode.yaml") {
		t.Fatalf("per-file WARN must name the unreadable file: %q", got)
	}
}
