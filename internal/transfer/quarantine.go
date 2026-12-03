package transfer

import (
	"os"
	"path/filepath"
	"strings"
	"time"
)

// A marker marks what one incoming transfer creates as coming from another computer:
// on macOS com.apple.quarantine, so Gatekeeper checks it before it is opened, as for
// AirDrop or a browser download, and ChimeraLink's own engineering.chimera.link.received,
// which copies keep (scripts/install-macos.sh looks for both); nothing on other systems.
//
// Items are marked as they are created, while they are still in the transfer's
// temporary folder: a file through its open descriptor before any of its content is
// written, a folder right after it was made. So nothing ever shows up unmarked in
// the download folder, and no walk over the received tree delays placing it after
// the last byte arrived. Marking is best effort: the first failure is logged, once
// per transfer, and never fails the transfer.
//
// A marker is used by the one goroutine that receives the transfer. A nil marker
// (received items are not marked on this system) does nothing.
type marker struct {
	logf   func(format string, args ...any)
	id     string // the transfer, for the log
	value  string // the attribute's value
	ops    markOps
	root   string              // the temporary folder (never marked itself)
	dirs   map[string]struct{} // folders below root that were marked (or tried)
	logged bool
}

// markOps mark an item (on macOS: set its quarantine and received attributes): path on
// a path (never following a symlink), file on an open file.
type markOps struct {
	path func(path, value string) error
	file func(f *os.File, value string) error
}

// newMarker returns the marker of transfer x, whose items are created below root;
// nil where received items are not marked (Manager.markOps lets tests mark
// everywhere).
func (m *Manager) newMarker(x *xfer, root string) *marker {
	ops := markOps{path: quarantine, file: quarantineFile}
	switch {
	case m.markOps != nil:
		ops = *m.markOps
	case !quarantineSupported:
		return nil
	}
	return &marker{
		logf: m.logf, id: x.id, value: quarantineValue(time.Now()), ops: ops,
		root: filepath.Clean(root), dirs: make(map[string]struct{}),
	}
}

// file marks f, a file the transfer just created, before anything is written to it.
func (mk *marker) file(f *os.File) {
	if mk != nil {
		mk.note(mk.ops.file(f, mk.value))
	}
}

// item marks the file or folder p itself (placing copies items it creates this way).
func (mk *marker) item(p string) {
	if mk != nil {
		mk.note(mk.ops.path(p, mk.value))
	}
}

// folders marks dir and every folder above it below root that is not marked yet,
// parents first. The receive pipeline calls it right after the tree resolver made
// a file's or a folder entry's folders. Paths outside root are never marked.
func (mk *marker) folders(dir string) {
	if mk == nil {
		return
	}
	var todo []string
	for d := filepath.Clean(dir); ; d = filepath.Dir(d) {
		if _, done := mk.dirs[d]; done || !strings.HasPrefix(d, mk.root+string(filepath.Separator)) {
			break
		}
		todo = append(todo, d)
	}
	for i := len(todo) - 1; i >= 0; i-- {
		mk.dirs[todo[i]] = struct{}{}
		mk.item(todo[i])
	}
}

// note logs the first marking failure of the transfer.
func (mk *marker) note(err error) {
	if err != nil && !mk.logged {
		mk.logged = true
		mk.logf("transfer: %s: couldn't mark the received items as downloaded: %v", mk.id, err)
	}
}
