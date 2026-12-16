package parserdef

import (
	"io"
	"io/fs"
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

// TestLoadWithPlainFileOverrideAncestorWarns pins the Load-side counterpart
// of TestListWithUnreadableOverrideDirWarns: a plain file where the override
// dir or one of its ancestors should be must warn and fall back to the
// embedded schema on every platform. On Unix the read already fails with
// ENOTDIR; on Windows it fails with ERROR_PATH_NOT_FOUND (fs.ErrNotExist), so
// only the Windows run depends on the loader walking ancestors instead of
// trusting the error alone.
func TestLoadWithPlainFileOverrideAncestorWarns(t *testing.T) {
	tests := []struct {
		name  string
		plain string // path under the temp home turned into a plain file
	}{
		{name: "override dir is a file", plain: filepath.Join(".config", "seek", "parsers")},
		{name: "override dir ancestor is a file", plain: filepath.Join(".config", "seek")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tmpHome := t.TempDir()
			t.Setenv("HOME", tmpHome)
			t.Setenv("USERPROFILE", tmpHome)

			plainPath := filepath.Join(tmpHome, tc.plain)
			if err := os.MkdirAll(filepath.Dir(plainPath), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(plainPath, []byte("x"), 0o644); err != nil {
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
			if !strings.Contains(got, "WARN: parser override") || !strings.Contains(got, "using embedded schema") {
				t.Fatalf("shadowed override was not warned: %q", got)
			}
		})
	}
}

// TestIsAbsentOverrideWithPlainAncestor pins the Windows error mapping
// directly and portably: ERROR_PATH_NOT_FOUND arrives as a bare
// fs.ErrNotExist, so a plain-file ancestor must read as
// present-but-unreadable even when the error carries no ENOTDIR, while a
// genuinely missing path stays absent (silent).
func TestIsAbsentOverrideWithPlainAncestor(t *testing.T) {
	tmp := t.TempDir()
	plain := filepath.Join(tmp, "seek")
	if err := os.WriteFile(plain, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	if isAbsentOverride(filepath.Join(plain, "parsers", "opencode.yaml"), fs.ErrNotExist) {
		t.Error("plain-file ancestor treated as absent; Windows Load would stay silent")
	}
	if !isAbsentOverride(filepath.Join(tmp, "missing", "opencode.yaml"), fs.ErrNotExist) {
		t.Error("genuinely missing override treated as present; Load would warn spuriously")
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
	if !strings.Contains(got, "skipping user overrides") {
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

// TestListWithParentFileShadowingOverrideDirWarnsOnce pins shape 2: a plain
// file at an ancestor (~/.config/seek) shadows the whole override dir. On
// Unix Stat(overrideDir) fails ENOTDIR so the single-Stat pre-check missed
// it and every per-schema read warned; on Windows ENOTDIR maps to
// ErrNotExist so it warned zero times. Either way the root cause must warn
// exactly once and embedded schemas must still be served.
func TestListWithParentFileShadowingOverrideDirWarnsOnce(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	t.Setenv("USERPROFILE", tmpHome)

	configDir := filepath.Join(tmpHome, ".config")
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "seek"), []byte("x"), 0o644); err != nil {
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
	if n := strings.Count(got, "WARN: parser override"); n != 1 {
		t.Fatalf("parent-file-shadowed override dir warned %d times, want exactly 1: %q", n, got)
	}
	if !strings.Contains(got, "skipping user overrides") {
		t.Fatalf("parent-file-shadowed override dir was not warned as skipped: %q", got)
	}
}

// TestListWithUnreadableOverrideDirPermissionsWarnsOnce pins shape 1: a
// directory without execute permission (000, or r-only 444) cannot be
// traversed to stat/read children, so every per-schema read fails with the
// same EACCES. The pre-check must collapse that to a single directory WARN.
// (444 previously warned per schema with no directory WARN at all, because
// ReadDir succeeds without x.)
func TestListWithUnreadableOverrideDirPermissionsWarnsOnce(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("chmod does not block reads on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("chmod 000 does not block root reads")
	}
	for _, tt := range []struct {
		name string
		mode os.FileMode
	}{
		{"000", 0o000},
		{"444", 0o444},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tmpHome := t.TempDir()
			t.Setenv("HOME", tmpHome)
			t.Setenv("USERPROFILE", tmpHome)

			overrideDir := filepath.Join(tmpHome, ".config", "seek", "parsers")
			if err := os.MkdirAll(overrideDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(overrideDir, tt.mode); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(overrideDir, 0o755) })

			drain := captureStderr(t)
			defs, err := List()
			if err != nil {
				t.Fatalf("List must still serve embedded schemas: %v", err)
			}
			if len(defs) == 0 {
				t.Fatal("List returned no embedded schemas")
			}
			got := drain()
			if n := strings.Count(got, "WARN: parser override"); n != 1 {
				t.Fatalf("unreadable override dir (mode %s) warned %d times, want exactly 1: %q", tt.name, n, got)
			}
			if !strings.Contains(got, "skipping user overrides") {
				t.Fatalf("unreadable override dir (mode %s) was not warned as skipped: %q", tt.name, got)
			}
			if strings.Contains(got, ".seek-probe-missing") {
				t.Fatalf("unreadable override dir (mode %s) leaked probe filename: %q", tt.name, got)
			}
		})
	}
}

// TestListWithExecuteOnlyOverrideDirStillLoadsOverrides pins the x-only
// (111) preservation case: the dir can be traversed (child stat/read work)
// but not listed, so the traversability probe must not block it — overrides
// still load via the per-schema path and the failing ReadDir warns once.
func TestListWithExecuteOnlyOverrideDirStillLoadsOverrides(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("chmod does not block reads on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("chmod 111 does not block root reads")
	}
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	t.Setenv("USERPROFILE", tmpHome)

	overrideDir := filepath.Join(tmpHome, ".config", "seek", "parsers")
	if err := os.MkdirAll(overrideDir, 0o755); err != nil {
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
	if err := os.WriteFile(filepath.Join(overrideDir, "opencode.yaml"), overrideContent, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(overrideDir, 0o111); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(overrideDir, 0o755) })

	drain := captureStderr(t)
	defs, err := List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	var found *LoadedDef
	for i := range defs {
		if defs[i].Name == "opencode" {
			found = &defs[i]
		}
	}
	if found == nil || !found.Override || found.Def == nil || found.Def.Description != "OVERRIDE VERSION" {
		t.Fatalf("opencode = %+v, want the user override loaded through the x-only dir", found)
	}
	got := drain()
	if n := strings.Count(got, "WARN: parser override"); n != 1 {
		t.Fatalf("x-only override dir warned %d times, want exactly 1 (the ReadDir WARN): %q", n, got)
	}
	if !strings.Contains(got, "skipping user overrides") {
		t.Fatalf("x-only override dir was not warned as skipped for user-only overrides: %q", got)
	}
}

// TestListWithMissingOverrideDirStaysSilent is the regression guard for the
// normal case: no override dir at all must stay completely silent.
func TestListWithMissingOverrideDirStaysSilent(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	t.Setenv("USERPROFILE", tmpHome)

	drain := captureStderr(t)
	defs, err := List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(defs) == 0 {
		t.Fatal("List returned no embedded schemas")
	}
	if got := drain(); got != "" {
		t.Fatalf("missing override dir produced output: %q", got)
	}
}
