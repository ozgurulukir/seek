package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestWarnPrefixConvention guards the log-prefix convention: diagnostics
// logged by the commands and library start with "WARN:". The "WARNING:"
// and "warning:" spellings were normalized away once and nothing pinned
// them, so a regression would fragment grep-driven triage ("grep WARN").
// Only non-test sources are scanned; tests may quote the old spellings
// when asserting the normalized output. The match is a deliberately
// strict case-insensitive substring: any literal "warning:" in non-test
// source trips it, including comments — paraphrase instead. main.go is
// included because it is the only non-test source at the repo root and
// logs to stderr; third_party/ is excluded as vendored leaf code outside
// seek's log surface.
func TestWarnPrefixConvention(t *testing.T) {
	roots := []string{"cmd", "internal", "main.go"}
	var offenders []string
	for _, root := range roots {
		walkErr := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			for i, line := range strings.Split(string(data), "\n") {
				if strings.Contains(strings.ToLower(line), "warning:") {
					offenders = append(offenders, fmt.Sprintf("%s:%d", path, i+1))
				}
			}
			return nil
		})
		if walkErr != nil {
			t.Fatalf("walk %s: %v", root, walkErr)
		}
	}
	if len(offenders) > 0 {
		t.Errorf("log prefix convention: use WARN: instead of the warning: variants:\n%s",
			strings.Join(offenders, "\n"))
	}
}
