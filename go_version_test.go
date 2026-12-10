package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// goVersionPinRE matches the spellings that carry a Go toolchain version:
// "go 1.27.5" (the go directive and prose), "go1.27.5" (GOTOOLCHAIN), and
// "Go-1.27.5" (the README badge). Major.minor-only mentions ("Go 1.27+")
// are not pins and do not match.
var goVersionPinRE = regexp.MustCompile(`(?i)\bgo[- ](1\.[0-9]+\.[0-9]+)\b`)

// goVersionPinnedFiles spell out the toolchain version outside the
// CHANGELOG. A new pin belongs here too.
var goVersionPinnedFiles = []string{
	"AGENTS.md",
	"CONTRIBUTING.md",
	"README.md",
	filepath.Join(".github", "workflows", "test.yml"),
	filepath.Join(".github", "workflows", "release.yml"),
}

// TestGoVersionConsistency guards the "keep GOTOOLCHAIN matched to go.mod"
// rule (see AGENTS.md). Every spelled-out toolchain version must equal the
// go directive, and the release gate must read its pin from go.mod rather
// than hardcode one: a stale pin there fails `make release` outright once
// go.mod requires a newer toolchain.
func TestGoVersionConsistency(t *testing.T) {
	want := goDirectiveVersion(t)
	for _, path := range goVersionPinnedFiles {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		for i, line := range strings.Split(string(data), "\n") {
			for _, m := range goVersionPinRE.FindAllStringSubmatch(line, -1) {
				if m[1] != want {
					t.Errorf("%s:%d: Go version %s does not match go.mod (go %s) — bump every pin together with go.mod", path, i+1, m[1], want)
				}
			}
		}
	}

	script, err := os.ReadFile(filepath.Join("scripts", "release.sh"))
	if err != nil {
		t.Fatalf("read release script: %v", err)
	}
	if strings.Contains(string(script), "GOTOOLCHAIN=go1.") {
		t.Errorf("scripts/release.sh hardcodes its GOTOOLCHAIN pin; read it from go.mod so it cannot drift")
	}
}

// goDirectiveVersion returns the version of go.mod's go directive.
func goDirectiveVersion(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile("go.mod")
	if err != nil {
		t.Fatalf("read go.mod: %v", err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		if v, ok := strings.CutPrefix(line, "go "); ok {
			return strings.TrimSpace(v)
		}
	}
	t.Fatal("go.mod has no go directive")
	return ""
}
