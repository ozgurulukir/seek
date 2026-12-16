package parserdef

import (
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"
)

//go:embed parsers/*.yaml
var embeddedSchemas embed.FS

// parserOverrideDir returns the user override directory for schemas.
// Defaults to ~/.config/seek/parsers/.
func parserOverrideDir() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "seek", "parsers")
}

// isAbsentOverride reports whether err means "no override file/dir here".
// On Windows this cannot be told from the error alone: a missing file and
// a plain file where a directory is expected both surface as
// ERROR_PATH_NOT_FOUND, which Go maps onto both fs.ErrNotExist and
// syscall.ENOTDIR. Existence is therefore checked on disk: only a path
// that is actually there counts as present-but-unreadable.
func isAbsentOverride(path string, err error) bool {
	if !errors.Is(err, fs.ErrNotExist) {
		return false
	}
	// The path exists (e.g. a plain file where a directory is expected):
	// present-but-unreadable, not absent.
	if _, statErr := os.Stat(path); statErr == nil {
		return false
	}
	// On Windows a plain file at an ancestor makes the read and the stat
	// above both fail with ERROR_PATH_NOT_FOUND (fs.ErrNotExist), hiding
	// the override behind a "missing" error: walk ancestors so the shape
	// still warns here, as it does on Unix (ENOTDIR).
	if _, blocked := nonDirComponent(filepath.Dir(path)); blocked {
		return false
	}
	return true
}

// nonDirComponent walks path and its ancestors and returns the first
// component that exists but is not a directory. Deeper paths under a
// plain file surface as ENOTDIR on Unix and as ERROR_PATH_NOT_FOUND
// (fs.ErrNotExist) on Windows, so an explicit walk is the only portable
// way to name the shadowing component.
func nonDirComponent(path string) (string, bool) {
	for p := path; ; {
		if info, err := os.Stat(p); err == nil {
			if !info.IsDir() {
				return p, true
			}
			// Every ancestor of an existing directory is a directory, so
			// the walk can stop at the first one that resolves.
			return "", false
		}
		parent := filepath.Dir(p)
		if parent == p {
			return "", false
		}
		p = parent
	}
}

// warnOverrideUnreadable surfaces override files that exist but cannot be
// read: silently falling back to the embedded schema (or skipping the
// override) would hide a real configuration problem behind a working-looking
// sync. ENOENT stays silent — absence is the normal no-override case.
func warnOverrideUnreadable(path string, err error, action string) {
	if isAbsentOverride(path, err) {
		return
	}
	fmt.Fprintf(os.Stderr, "WARN: parser override %s unreadable, %s: %v\n", path, action, err)
}

// Load reads a parser definition by name. It first checks the user override
// directory (~/.config/seek/parsers/<name>.yaml), then falls back to the
// embedded defaults. A user file completely overrides the embedded one (no merge).
func Load(name string) (*ParserDef, error) {
	// Sanitize: reject names with path separators or ".." to prevent path traversal.
	if strings.ContainsAny(name, "/\\") || strings.Contains(name, "..") {
		return nil, fmt.Errorf("invalid parser name %q: must not contain path separators or '..'", name)
	}

	// 1. User override (if present, it wins).
	overridePath := filepath.Join(parserOverrideDir(), name+".yaml")
	data, err := os.ReadFile(overridePath)
	if err == nil {
		def, err := parseSchema(data, overridePath)
		if err != nil {
			return nil, err
		}
		return def, nil
	}
	warnOverrideUnreadable(overridePath, err, "using embedded schema")

	// 2. Embedded default.
	data, err = embeddedSchemas.ReadFile("parsers/" + name + ".yaml")
	if err != nil {
		return nil, fmt.Errorf("parser schema %q not found (neither embedded nor in %s): %w",
			name, parserOverrideDir(), err)
	}
	return parseSchema(data, "embed:parsers/"+name+".yaml")
}

// parseSchema unmarshals and validates a schema.
func parseSchema(data []byte, source string) (*ParserDef, error) {
	// Use strict decoding to reject unknown fields.
	dec := yaml.NewDecoder(strings.NewReader(string(data)))
	dec.KnownFields(true)
	var def ParserDef
	if err := dec.Decode(&def); err != nil {
		return nil, fmt.Errorf("parse schema %s: %w", source, err)
	}
	if err := def.Validate(); err != nil {
		return nil, fmt.Errorf("validate schema %s: %w", source, err)
	}
	return &def, nil
}

// LoadedDef is a parser definition with metadata about its provenance.
type LoadedDef struct {
	Name     string // schema name (filename without .yaml)
	Embedded bool   // true if loaded from embedded defaults
	Override bool   // true if a user override exists
	Def      *ParserDef
}

// List returns all available parser definitions: embedded defaults plus any
// user overrides that don't shadow an embedded schema.
func List() ([]LoadedDef, error) {
	return listFrom(parserOverrideDir())
}

// overrideDirBlocked reports whether the override directory cannot be
// traversed at all, so every per-schema override read would fail with the
// same root cause. Two shapes are detected deterministically before any
// per-schema goroutine runs (dedup there would name a nondeterministic
// schema):
//
//   - a plain file at the override dir or any ancestor (e.g.
//     ~/.config/seek is a file): Stat(dir) alone fails ENOTDIR on Unix
//     (and surfaces as ErrNotExist on Windows, where ENOTDIR maps onto
//     it), so nonDirComponent walks ancestors and names the component
//     that exists but is not a directory — this covers Windows
//     deterministically.
//   - a dir without execute permission (000 or r-only 444): Stat(dir)
//     succeeds, but Stat of a child fails EACCES. Probe an improbable
//     missing child: ErrPermission means blocked; ErrNotExist means
//     traversable (a missing dir stays silent, and an x-only 111 dir
//     still loads overrides — listing it is processUserOverrides'
//     concern, not this gate's). Any other probe error (e.g. ENOTDIR
//     from a race, or ELOOP) is treated as blocked: one WARN beats
//     per-schema spam, and the ancestor walk has already ruled out the
//     plain-file shapes that would otherwise explain ENOTDIR.
//
// The probe-to-read window is a TOCTOU race, but the worst outcome is a
// duplicate WARN, never a wrong schema.
func overrideDirBlocked(dir string) (bool, error) {
	if dir == "" {
		return false, nil
	}
	if blockedPath, blocked := nonDirComponent(dir); blocked {
		return true, fmt.Errorf("not a directory: %s", blockedPath)
	}
	_, err := os.Stat(filepath.Join(dir, ".seek-probe-missing"))
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return true, &fs.PathError{Op: pe.Op, Path: dir, Err: pe.Err}
	}
	return true, err
}

func listFrom(overrideDir string) ([]LoadedDef, error) {
	// Collect embedded schema names.
	entries, err := embeddedSchemas.ReadDir("parsers")
	if err != nil {
		return nil, fmt.Errorf("read embedded schemas: %w", err)
	}

	var (
		result []LoadedDef
		seen   = make(map[string]bool, len(entries))
		mu     sync.Mutex
	)

	// A blocked override dir (plain-file ancestor, or no execute
	// permission) shadows every per-schema override read with the same
	// root cause. Detect it once here so processEmbedded does not
	// re-warn per embedded schema, and warn exactly once for the dir;
	// processUserOverrides then early-returns without re-warning. When
	// not blocked, processUserOverrides keeps its own ReadDir WARN
	// (e.g. an x-only dir it cannot list but can traverse).
	blocked, blockErr := overrideDirBlocked(overrideDir)
	if blocked {
		fmt.Fprintf(os.Stderr, "WARN: parser override dir %s unreadable, skipping user overrides: %v\n", overrideDir, blockErr)
	}

	processEmbedded(overrideDir, entries, blocked, &result, seen, &mu)
	processUserOverrides(overrideDir, blocked, &result, seen, &mu)

	sort.Slice(result, func(i, j int) bool {
		return result[i].Name < result[j].Name
	})
	return result, nil
}

func processEmbedded(overrideDir string, entries []os.DirEntry, blocked bool, result *[]LoadedDef, seen map[string]bool, mu *sync.Mutex) {
	var wg sync.WaitGroup
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".yaml") {
			continue
		}
		name := strings.TrimSuffix(e.Name(), ".yaml")

		wg.Add(1)
		go func(entry os.DirEntry, schemaName string) {
			defer wg.Done()

			loaded, ok := loadEmbeddedOrOverride(overrideDir, entry, schemaName, blocked)
			if !ok {
				return
			}

			mu.Lock()
			*result = append(*result, loaded)
			seen[schemaName] = true
			mu.Unlock()
		}(e, name)
	}
	wg.Wait()
}

func loadEmbeddedOrOverride(overrideDir string, entry os.DirEntry, schemaName string, blocked bool) (LoadedDef, bool) {
	// If a user override exists, it completely wins (consistent with Load).
	// When the override dir is blocked (plain-file ancestor or no
	// execute permission) every read fails with the same cause, already
	// warned once for the dir by listFrom — skip the read and its
	// duplicate WARN.
	if !blocked {
		overridePath := filepath.Join(overrideDir, schemaName+".yaml")
		overrideData, oErr := os.ReadFile(overridePath)
		if oErr == nil {
			def, err := parseSchema(overrideData, overridePath)
			loaded := LoadedDef{
				Name:     schemaName,
				Embedded: true,       // an embedded version exists
				Override: err == nil, // override is true only if user override parsed successfully
				Def:      def,
			}
			if err != nil {
				loaded.Def = nil // parse error → nil def
			}
			return loaded, true
		}
		warnOverrideUnreadable(overridePath, oErr, "using embedded schema")
	}

	// No override — use the embedded version.
	data, err := embeddedSchemas.ReadFile("parsers/" + entry.Name())
	if err != nil {
		return LoadedDef{}, false
	}
	def, err := parseSchema(data, "embed:parsers/"+entry.Name())
	if err != nil {
		return LoadedDef{Name: schemaName, Embedded: true, Override: false, Def: nil}, true
	}

	return LoadedDef{
		Name:     schemaName,
		Embedded: true,
		Override: false,
		Def:      def,
	}, true
}

func processUserOverrides(overrideDir string, blocked bool, result *[]LoadedDef, seen map[string]bool, mu *sync.Mutex) {
	if blocked {
		return // already warned once for the dir by listFrom
	}
	overrideEntries, err := os.ReadDir(overrideDir)
	if err != nil {
		// A missing override dir is the normal no-overrides case; anything
		// else silently hiding every user override is worth a WARN.
		if !isAbsentOverride(overrideDir, err) {
			fmt.Fprintf(os.Stderr, "WARN: parser override dir %s unreadable, skipping user overrides: %v\n", overrideDir, err)
		}
		return
	}

	var wg sync.WaitGroup
	for _, e := range overrideEntries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".yaml") {
			continue
		}
		name := strings.TrimSuffix(e.Name(), ".yaml")

		// We can check 'seen' without locking here since processEmbedded finished.
		if seen[name] {
			continue // already handled as embedded+override
		}

		wg.Add(1)
		go func(entry os.DirEntry, schemaName string) {
			defer wg.Done()

			overridePath := filepath.Join(overrideDir, entry.Name())
			data, err := os.ReadFile(overridePath)
			if err != nil {
				warnOverrideUnreadable(overridePath, err, "skipping")
				return
			}
			def, err := parseSchema(data, overridePath)
			loaded := LoadedDef{
				Name:     schemaName,
				Embedded: false,
				Override: true,
				Def:      def,
			}
			if err != nil {
				loaded.Def = nil
			}

			mu.Lock()
			*result = append(*result, loaded)
			mu.Unlock()
		}(e, name)
	}
	wg.Wait()
}
