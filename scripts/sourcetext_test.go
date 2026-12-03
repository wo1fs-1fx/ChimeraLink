// Tests of the repository's text files as they are published.
package scripts

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

// repoRoot returns the module root: the nearest folder at or above the working
// directory (the package folder while tests run) that holds go.mod.
func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("no go.mod at or above the working directory")
		}
		dir = parent
	}
}

// hiddenRune reports whether r shows as nothing, or as a line break, in editors, diffs
// and on GitHub while still being part of the text: bidirectional embeddings,
// overrides and isolates (they can make code display in another order than the one
// the compiler reads), zero-width and other format characters, line and paragraph
// separators, spaces other than U+0020, and control characters other than tab, line
// feed and carriage return.
func hiddenRune(r rune) bool {
	switch {
	case r == ' ' || r == '\t' || r == '\n' || r == '\r':
		return false
	default:
		return unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp, unicode.Zs) || unicode.IsControl(r)
	}
}

// TestSourceFilesHaveNoHiddenCharacters: no text file in the repository holds such a
// character as it is. Code and tests that handle them write them as escapes ("\u202e"),
// so what a reader sees is what the compiler reads, and GitHub shows no "hidden or
// bidirectional Unicode text" warning. Build output, editor folders and binary files
// (images, fonts) are skipped.
func TestSourceFilesHaveNoHiddenCharacters(t *testing.T) {
	root := repoRoot(t)
	skip := map[string]bool{
		".git": true, ".claude": true, ".idea": true, ".vscode": true,
		"build": true, "dist": true, "node_modules": true,
	}
	checked := 0
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p != root && skip[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if bytes.IndexByte(data, 0) >= 0 || !utf8.Valid(data) {
			return nil // binary
		}
		checked++
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		for i, line := range strings.Split(string(data), "\n") {
			for _, r := range line {
				if hiddenRune(r) {
					t.Errorf("%s:%d: raw U+%04X: write it as an escape (\\u%04x) instead", filepath.ToSlash(rel), i+1, r, r)
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// Guard against walking the wrong folder: the repository has well over 100 text files.
	if checked < 100 {
		t.Fatalf("only %d text files under %s", checked, root)
	}
}
