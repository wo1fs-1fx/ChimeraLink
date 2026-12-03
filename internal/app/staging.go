package app

import (
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"chimeralink/internal/fsutil"
	"chimeralink/internal/protocol"
)

// maxStagePaths bounds one staging request.
const maxStagePaths = 10000

// Stage replaces the staged items with paths (absolute local files or folders),
// emits "staged" and attention{reason:"staged"} and returns the new StagedView.
func (a *App) Stage(paths []string) (*StagedView, error) {
	v, err := buildStaged(paths)
	if err != nil {
		return nil, err
	}
	a.stageMu.Lock()
	a.staged = v
	a.hub.publish("staged", v)
	a.stageMu.Unlock()
	a.hub.publish("attention", attention{Reason: "staged"})
	return v, nil
}

// Unstage clears the staged items.
func (a *App) Unstage() {
	a.stageMu.Lock()
	defer a.stageMu.Unlock()
	if a.staged == nil {
		return
	}
	a.staged = nil
	a.hub.publish("staged", nil)
}

// currentStaged returns the staged items or nil. The view is immutable once built.
func (a *App) currentStaged() *StagedView {
	a.stageMu.Lock()
	defer a.stageMu.Unlock()
	return a.staged
}

// sendStaged sends the staged items. Staging is taken atomically (so a double
// click cannot send twice) and restored if the send could not start.
func (a *App) sendStaged(peerID string) (string, error) {
	a.stageMu.Lock()
	v := a.staged
	if v == nil || len(v.Paths) == 0 {
		a.stageMu.Unlock()
		return "", newError(http.StatusBadRequest, "Nothing is staged.")
	}
	a.staged = nil
	a.hub.publish("staged", nil)
	a.stageMu.Unlock()

	id, err := a.mgr.SendPaths(peerID, v.Paths)
	if err != nil {
		a.stageMu.Lock()
		if a.staged == nil {
			a.staged = v
			a.hub.publish("staged", v)
		}
		a.stageMu.Unlock()
		return "", sendError(err)
	}
	return id, nil
}

// buildStaged describes the given paths. Every path must be absolute and exist;
// duplicates are dropped. Folder sizes come from fsutil.DirSize (unknown sizes are
// reported as 0 rather than failing).
func buildStaged(paths []string) (*StagedView, error) {
	if len(paths) == 0 {
		return nil, newError(http.StatusBadRequest, "Nothing to stage.")
	}
	if len(paths) > maxStagePaths {
		return nil, newError(http.StatusBadRequest, "Too many items (at most %d).", maxStagePaths)
	}
	v := &StagedView{Items: []protocol.ItemSummary{}, Paths: []string{}}
	seen := make(map[string]bool, len(paths))
	for _, p := range paths {
		clean, err := cleanLocalPath(p)
		if err != nil {
			return nil, err
		}
		if seen[clean] {
			continue
		}
		seen[clean] = true
		item, err := describeItem(clean)
		if err != nil {
			return nil, err
		}
		v.Items = append(v.Items, item)
		v.Paths = append(v.Paths, clean)
		v.FileCount += item.Files
		v.TotalBytes += item.Size
	}
	return v, nil
}

// describeItem summarises one local file or folder.
func describeItem(path string) (protocol.ItemSummary, error) {
	fi, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return protocol.ItemSummary{}, newError(http.StatusBadRequest, "Can't find %s.", path)
	}
	if err != nil {
		return protocol.ItemSummary{}, newError(http.StatusBadRequest, "Can't read %s: %v", path, err)
	}
	item := protocol.ItemSummary{Name: filepath.Base(path), Dir: fi.IsDir()}
	if !fi.IsDir() {
		item.Size, item.Files = fi.Size(), 1
		return item, nil
	}
	if size, files, err := fsutil.DirSize(path); err == nil {
		item.Size, item.Files = size, files
	}
	return item, nil
}

// cleanLocalPath validates an absolute local path and cleans it.
func cleanLocalPath(p string) (string, error) {
	if strings.TrimSpace(p) == "" || strings.ContainsRune(p, 0) {
		return "", newError(http.StatusBadRequest, "Invalid path %q.", p)
	}
	if !filepath.IsAbs(p) {
		return "", newError(http.StatusBadRequest, "Paths must be absolute (got %q).", p)
	}
	return filepath.Clean(p), nil
}

// cleanLocalPaths applies cleanLocalPath to every path.
func cleanLocalPaths(paths []string) ([]string, error) {
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		c, err := cleanLocalPath(p)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, nil
}
