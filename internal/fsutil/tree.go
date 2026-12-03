package fsutil

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// TreeResolver maps manifest paths onto a directory tree under Root, sanitising every
// component and resolving collisions consistently. Not safe for concurrent use.
//
// Each original directory path is resolved once and memoised, so all files below a
// directory land in the same resolved directory. Collisions (two different original
// names that sanitise to the same name, or that differ only by case, or a file and a
// directory with the same resolved name) are resolved with UniqueName semantics.
// Names already assigned in this tree are compared case-insensitively
// (strings.ToLower) in addition to the on-disk check.
//
// The resolver never reuses anything that already exists on disk (the on-disk check
// uses os.Lstat), so a symlink planted inside Root is never followed: a colliding
// name simply gets a " (n)" suffix. Directories are created one level at a time with
// os.Mkdir and anything unexpected found in their place (a symlink or a file) is an
// error. Callers should create files with O_CREATE|O_EXCL so that they cannot write
// through a symlink that appears after Resolve returns.
type TreeResolver struct {
	Root string

	dirs  map[string]string          // original dir path → resolved slash path under Root
	names map[string]map[string]bool // resolved parent ("" = Root) → lower-cased names in use
	top   []string                   // resolved top-level names, in first-resolved order
}

// NewTreeResolver returns a resolver rooted at root (which must already exist).
func NewTreeResolver(root string) *TreeResolver {
	t := &TreeResolver{Root: root}
	t.init()
	return t
}

func (t *TreeResolver) init() {
	if t.dirs == nil {
		t.dirs = make(map[string]string)
	}
	if t.names == nil {
		t.names = make(map[string]map[string]bool)
	}
}

// Resolve validates relPath (ValidateRelPath), resolves it and returns the absolute
// destination path under Root. For isDir=true it creates the directory (MkdirAll,
// 0755); for files it creates the parent directories but not the file. The returned
// path is guaranteed (after filepath.Clean) to be inside Root.
func (t *TreeResolver) Resolve(relPath string, isDir bool) (string, error) {
	if err := ValidateRelPath(relPath); err != nil {
		return "", err
	}
	if t.Root == "" {
		return "", errors.New("fsutil: tree resolver has no root")
	}
	t.init()

	parent := "" // resolved slash path of the current parent directory
	start := 0   // byte offset of the current component in relPath
	for {
		end := strings.IndexByte(relPath[start:], '/')
		if end < 0 {
			break
		}
		end += start
		var err error
		parent, err = t.resolveDir(relPath[:end], parent, relPath[start:end])
		if err != nil {
			return "", err
		}
		start = end + 1
	}
	last := relPath[start:]

	var rel string
	if isDir {
		var err error
		if rel, err = t.resolveDir(relPath, parent, last); err != nil {
			return "", err
		}
	} else {
		name, err := t.claim(parent, SanitizeComponent(last), false)
		if err != nil {
			return "", err
		}
		rel = joinSlash(parent, name)
	}
	return t.inside(rel)
}

// TopLevel returns the resolved names of the top-level items (direct children of Root)
// in the order they were first resolved.
func (t *TreeResolver) TopLevel() []string { return slices.Clone(t.top) }

// resolveDir returns the resolved slash path for the original directory path orig
// (whose last component is comp and whose parent resolved to parent), creating the
// directory on first use.
func (t *TreeResolver) resolveDir(orig, parent, comp string) (string, error) {
	if rel, ok := t.dirs[orig]; ok {
		return rel, nil
	}
	name, err := t.claim(parent, SanitizeComponent(comp), true)
	if err != nil {
		return "", err
	}
	rel := joinSlash(parent, name)
	abs, err := t.inside(rel)
	if err != nil {
		return "", err
	}
	if err := mkdirPlain(abs); err != nil {
		return "", err
	}
	t.dirs[orig] = rel
	return rel, nil
}

// mkdirPlain creates the directory abs (0755). If something appeared there after
// the uniqueness check it is accepted only if it is a real directory: a symlink (or
// anything else) is refused, never followed.
func mkdirPlain(abs string) error {
	err := os.Mkdir(abs, 0o755)
	if err == nil {
		return nil
	}
	if !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("fsutil: create folder: %w", err)
	}
	if fi, lerr := os.Lstat(abs); lerr != nil || !fi.IsDir() {
		return fmt.Errorf("fsutil: refusing to use %s: not a plain directory", abs)
	}
	return nil
}

// claim picks a free name for a new child of parent (UniqueName semantics plus the
// case-insensitive set of names already assigned in this tree) and records it.
func (t *TreeResolver) claim(parent, name string, isDir bool) (string, error) {
	set := t.names[parent]
	if set == nil {
		set = make(map[string]bool)
		t.names[parent] = set
	}
	dir, err := t.inside(parent)
	if err != nil {
		return "", err
	}
	chosen, err := UniqueName(dir, name, isDir, func(n string) bool { return set[strings.ToLower(n)] })
	if err != nil {
		return "", err
	}
	set[strings.ToLower(chosen)] = true
	if parent == "" {
		t.top = append(t.top, chosen)
	}
	return chosen, nil
}

// inside converts a resolved slash path to an absolute path and verifies that it is
// Root itself (rel == "") or strictly inside Root.
func (t *TreeResolver) inside(rel string) (string, error) {
	root := filepath.Clean(t.Root)
	if rel == "" {
		return root, nil
	}
	abs := filepath.Join(root, filepath.FromSlash(rel))
	r, err := filepath.Rel(root, abs)
	if err != nil || r == "." || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) || filepath.IsAbs(r) {
		return "", fmt.Errorf("fsutil: resolved path escapes the destination folder")
	}
	return abs, nil
}

func joinSlash(parent, name string) string {
	if parent == "" {
		return name
	}
	return parent + "/" + name
}
