package fsutil

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"chimeralink/internal/protocol"
)

// Errors of CollectSources that are not *fs.PathError. Their messages are written to
// be shown to users (after capitalising the first letter).
var (
	errNothingToSend = errors.New("nothing to send (only empty or system files were selected)")
	errTooManyFiles  = errors.New("too many files: at most " + strconv.Itoa(protocol.MaxFiles) + " can be sent at once")
)

// Source pairs a manifest entry with the absolute local path it is read from.
type Source struct {
	Entry   protocol.FileEntry
	AbsPath string // "" for directory entries
}

// CollectSources walks the given local paths (files or directories) and returns the
// manifest in a deterministic order (each argument in order; inside a directory,
// a depth-first walk sorted by name). A file argument becomes one entry named by its
// base name; a directory argument "…/Photos" yields "Photos" (dir entry) followed by
// "Photos/…" entries. Directories always get their own dir entry (so empty folders
// survive). Junk files (IsJunk) are skipped. Symlinks to files are followed (size and
// mtime of the target); symlinks to directories and other special files are skipped.
// Paths in entries use '/' separators. ModTime is unix milliseconds. Exec is set when
// any execute bit is set (always false on Windows). Returns an error if a path does
// not exist, if nothing remains to send, or if the manifest exceeds protocol.MaxFiles.
// Duplicate top-level names (e.g. two arguments both named "a.txt") are made unique
// with UniqueName-style " (1)" suffixes.
//
// Details: every name is passed through SanitizeComponent (so the manifest is always
// valid for receivers even for local names with backslashes or invalid UTF-8), and
// names that become equal (case-insensitively) within one folder are numbered like
// duplicate top-level names. A path given explicitly as an argument is followed even
// if it is a symlink to a directory; only symlinks found while walking a directory
// are skipped. Unreadable folders and folders nested deeper than protocol.MaxPathDepth
// are errors.
func CollectSources(paths []string) ([]Source, error) {
	c := collector{}
	top := nameSet{}
	for _, p := range paths {
		if p == "" {
			return nil, errors.New("empty path")
		}
		abs, err := filepath.Abs(p)
		if err != nil {
			return nil, err
		}
		info, err := os.Stat(abs) // explicit arguments are followed even if symlinks
		if err != nil {
			return nil, err
		}
		base := filepath.Base(abs)
		switch {
		case info.Mode().IsRegular():
			if IsJunk(base) {
				continue
			}
			if err := c.addFile(top.claim(SanitizeComponent(base), false), abs, info); err != nil {
				return nil, err
			}
		case info.IsDir():
			name := top.claim(SanitizeComponent(base), true)
			if err := c.addDir(name, info); err != nil {
				return nil, err
			}
			if err := c.walk(abs, name, 1); err != nil {
				return nil, err
			}
		default:
			// Devices, sockets, pipes: never sent.
		}
	}
	if len(c.out) == 0 {
		return nil, errNothingToSend
	}
	return c.out, nil
}

type collector struct {
	out []Source
}

func (c *collector) add(s Source) error {
	if len(c.out) >= protocol.MaxFiles {
		return errTooManyFiles
	}
	c.out = append(c.out, s)
	return nil
}

func (c *collector) addFile(rel, abs string, info fs.FileInfo) error {
	return c.add(Source{
		Entry: protocol.FileEntry{
			Path:    rel,
			Size:    info.Size(),
			ModTime: info.ModTime().UnixMilli(),
			Exec:    runtime.GOOS != "windows" && info.Mode().Perm()&0o111 != 0,
		},
		AbsPath: abs,
	})
}

func (c *collector) addDir(rel string, info fs.FileInfo) error {
	return c.add(Source{Entry: protocol.FileEntry{Path: rel, Dir: true, ModTime: info.ModTime().UnixMilli()}})
}

// walk appends the contents of the local directory abs, whose manifest path is rel
// and which has depth components, depth-first in name order.
func (c *collector) walk(abs, rel string, depth int) error {
	entries, err := os.ReadDir(abs)
	if err != nil {
		return err
	}
	names := nameSet{}
	for _, e := range entries {
		childAbs := filepath.Join(abs, e.Name())
		info, ok := entryInfo(e, childAbs)
		if !ok || !info.IsDir() && IsJunk(e.Name()) {
			continue
		}
		childRel := rel + "/" + names.claim(SanitizeComponent(e.Name()), info.IsDir())
		if depth+1 > protocol.MaxPathDepth || len(childRel) > protocol.MaxPathBytes {
			return fmt.Errorf("%q is nested too deeply to send", filepath.Base(abs))
		}
		if info.IsDir() {
			if err := c.addDir(childRel, info); err != nil {
				return err
			}
			if err := c.walk(childAbs, childRel, depth+1); err != nil {
				return err
			}
			continue
		}
		if err := c.addFile(childRel, childAbs, info); err != nil {
			return err
		}
	}
	return nil
}

// entryInfo returns the info to use for a directory entry found while walking:
// regular files and directories as they are, symlinks to regular files followed;
// everything else (directory symlinks, broken links, special files, entries that
// vanished) is skipped.
func entryInfo(e fs.DirEntry, abs string) (fs.FileInfo, bool) {
	typ := e.Type()
	switch {
	case typ&fs.ModeSymlink != 0:
		fi, err := os.Stat(abs)
		if err != nil || !fi.Mode().IsRegular() {
			return nil, false
		}
		return fi, true
	case typ.IsDir() || typ.IsRegular():
		fi, err := e.Info()
		if err != nil {
			return nil, false
		}
		if !fi.IsDir() && !fi.Mode().IsRegular() {
			return nil, false
		}
		return fi, true
	default:
		return nil, false
	}
}

// nameSet hands out names unique (case-insensitively) within one folder, numbering
// repeats like UniqueName.
type nameSet map[string]bool

func (s nameSet) claim(name string, isDir bool) string {
	for i := 0; ; i++ {
		cand := numberedName(name, isDir, i)
		if key := strings.ToLower(cand); !s[key] {
			s[key] = true
			return cand
		}
	}
}

// Summarize groups manifest entries into top-level items for display: one item per
// distinct first path component, in first-seen order. Dir is true if the top-level
// entry is a directory (or has children); Size and Files are recursive totals
// (Files counts regular files only; a single file has Files == 1).
func Summarize(entries []protocol.FileEntry) []protocol.ItemSummary {
	out := []protocol.ItemSummary{}
	index := make(map[string]int)
	for _, e := range entries {
		top, _, hasChild := strings.Cut(e.Path, "/")
		i, ok := index[top]
		if !ok {
			i = len(out)
			index[top] = i
			out = append(out, protocol.ItemSummary{Name: top})
		}
		it := &out[i]
		if hasChild || e.Dir {
			it.Dir = true
		}
		if !e.Dir {
			it.Size += e.Size
			it.Files++
		}
	}
	return out
}

// DirSize returns the total size and number of regular files below path (for UI
// summaries of staged items); a file returns its own size and 1.
//
// It counts what CollectSources would send: junk files are skipped, file symlinks
// inside folders are followed and directory symlinks skipped. Unreadable subfolders
// are skipped, and counting stops once more than protocol.MaxFiles files were seen.
func DirSize(path string) (size int64, files int, err error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, 0, err
	}
	switch {
	case info.Mode().IsRegular():
		if IsJunk(filepath.Base(path)) {
			return 0, 0, nil
		}
		return info.Size(), 1, nil
	case info.IsDir():
		sizeDir(path, &size, &files, 1)
		return size, files, nil
	default:
		return 0, 0, nil
	}
}

func sizeDir(abs string, size *int64, files *int, depth int) {
	if depth > protocol.MaxPathDepth || *files > protocol.MaxFiles {
		return
	}
	entries, err := os.ReadDir(abs)
	if err != nil {
		return
	}
	for _, e := range entries {
		childAbs := filepath.Join(abs, e.Name())
		info, ok := entryInfo(e, childAbs)
		if !ok {
			continue
		}
		if info.IsDir() {
			sizeDir(childAbs, size, files, depth+1)
		} else if !IsJunk(e.Name()) {
			*size += info.Size()
			*files++
		}
		if *files > protocol.MaxFiles {
			return
		}
	}
}
