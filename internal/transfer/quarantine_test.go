package transfer

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// markRecorder is a markOps that records what is marked (paths relative to the
// transfer's temporary folder) and the size of each file when it was marked.
type markRecorder struct {
	partial string // <download folder>/.chimeralink-partial
	fail    error  // returned by every mark

	mu      sync.Mutex
	counts  map[string]int // relative path → times marked
	written []string       // files that already had content when they were marked
}

func newMarkRecorder(downloadDir string, fail error) *markRecorder {
	return &markRecorder{partial: filepath.Join(downloadDir, partialDirName), fail: fail, counts: map[string]int{}}
}

func (r *markRecorder) ops() *markOps {
	return &markOps{
		path: func(p, _ string) error {
			r.note(p, 0)
			return r.fail
		},
		file: func(f *os.File, _ string) error {
			fi, err := f.Stat()
			if err != nil {
				return err
			}
			r.note(f.Name(), fi.Size())
			return r.fail
		},
	}
}

// rel turns a path in a transfer's temporary folder into the item's path below it.
func (r *markRecorder) rel(p string) string {
	rest, ok := strings.CutPrefix(p, r.partial+string(filepath.Separator))
	if !ok {
		return "outside: " + p
	}
	_, rel, _ := strings.Cut(rest, string(filepath.Separator)) // drop the transfer ID
	return filepath.ToSlash(rel)
}

func (r *markRecorder) note(p string, size int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rel := r.rel(p)
	r.counts[rel]++
	if size != 0 {
		r.written = append(r.written, rel)
	}
}

func (r *markRecorder) marked(rel string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.counts[rel] > 0
}

// walkTree returns the slash paths of everything below root.
func walkTree(root string) ([]string, error) {
	var out []string
	err := filepath.WalkDir(root, func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p != root {
			rel, _ := filepath.Rel(root, p)
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	})
	return out, err
}

// tree is walkTree for the test goroutine.
func tree(t *testing.T, root string) []string {
	t.Helper()
	out, err := walkTree(root)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// Received items are marked when they are created (files
// before their content is written, folders right after they were made), each once,
// so everything is marked by the time the last byte was written and nothing walks
// the received tree before it is placed.
func TestItemsMarkedWhenCreated(t *testing.T) {
	tn := newNet(t)
	a, b := tn.add("Alpha"), tn.add("Bravo")
	b.trust(a)
	rec := newMarkRecorder(b.dl, nil)
	b.m.markOps = rec.ops()
	var unmarked []string // items found without a mark while bytes were arriving
	chunks := 0
	b.m.recvChunkHook = func() {
		chunks++
		entries, _ := os.ReadDir(rec.partial)
		for _, e := range entries {
			items, _ := walkTree(filepath.Join(rec.partial, e.Name())) // runs on the receiving goroutine
			for _, rel := range items {
				if !rec.marked(rel) && !slices.Contains(unmarked, rel) {
					unmarked = append(unmarked, rel)
				}
			}
		}
	}

	mtime := time.Date(2024, 5, 6, 7, 8, 9, 0, time.UTC)
	src := filepath.Join(a.root, "Pkg")
	writeTestFile(t, filepath.Join(src, "top.bin"), randBytes(t, 3*copyBufferSize+17), 0o644, mtime)
	writeTestFile(t, filepath.Join(src, "sub", "deep", "x.bin"), randBytes(t, copyBufferSize+1), 0o755, mtime)
	writeTestFile(t, filepath.Join(src, "sub", "empty.txt"), nil, 0o644, mtime)
	if err := os.MkdirAll(filepath.Join(src, "emptydir", "inner"), 0o755); err != nil {
		t.Fatal(err)
	}
	single := writeTestFile(t, filepath.Join(a.root, "single.txt"), randBytes(t, 100), 0o644, mtime)
	id, err := a.m.SendPaths(b.id.ID, []string{src, single})
	if err != nil {
		t.Fatal(err)
	}
	bothDone(t, "transfer", a, b, id)
	if chunks == 0 {
		t.Fatal("the chunk hook never ran")
	}
	if len(unmarked) != 0 {
		t.Errorf("items without a mark while receiving: %q", unmarked)
	}
	received := append(tree(t, filepath.Join(b.dl, "Pkg")), "single.txt")
	for i, rel := range received[:len(received)-1] {
		received[i] = "Pkg/" + rel
	}
	received = append(received, "Pkg")
	rec.mu.Lock()
	for _, rel := range received {
		if n := rec.counts[rel]; n != 1 {
			t.Errorf("%s marked %d times", rel, n)
		}
	}
	if len(rec.counts) != len(received) {
		t.Errorf("marked %d items, received %d: %v", len(rec.counts), len(received), rec.counts)
	}
	if len(rec.written) != 0 {
		t.Errorf("files marked after content was written: %q", rec.written)
	}
	rec.mu.Unlock()
	// Marking changes nothing else: contents, modes and mtimes (folders too).
	assertSameTree(t, src, filepath.Join(b.dl, "Pkg"))
	assertSameTree(t, single, filepath.Join(b.dl, "single.txt"))
}

// Marking is best effort. Failures never fail the transfer and are logged once
// per transfer.
func TestMarkFailuresLoggedOncePerTransfer(t *testing.T) {
	tn := newNet(t)
	a, b := tn.add("Alpha"), tn.add("Bravo")
	b.trust(a)
	b.m.markOps = newMarkRecorder(b.dl, errors.New("attribute not supported")).ops()
	src := filepath.Join(a.root, "Folder")
	for _, name := range []string{"a.txt", "b/c.txt", "b/d/e.txt"} {
		writeTestFile(t, filepath.Join(src, filepath.FromSlash(name)), []byte(name), 0o644, time.Time{})
	}
	const msg = "couldn't mark the received items as downloaded: attribute not supported"
	for i := 1; i <= 2; i++ {
		id, err := a.m.SendPaths(b.id.ID, []string{src})
		if err != nil {
			t.Fatal(err)
		}
		bothDone(t, "transfer", a, b, id)
		if n := b.logCount(msg); n != i {
			t.Errorf("after %d transfers: %d log lines about marking", i, n)
		}
	}
	assertSameTree(t, src, filepath.Join(b.dl, "Folder"))
}

// A marker marks each folder once, parents first, and never the transfer's own
// folder or anything outside it; a nil marker does nothing.
func TestMarkerFolders(t *testing.T) {
	root := filepath.Join(t.TempDir(), "id")
	var marked []string
	m := &Manager{logf: t.Logf, markOps: &markOps{
		path: func(p, _ string) error {
			rel, err := filepath.Rel(root, p)
			if err != nil || strings.HasPrefix(rel, "..") {
				rel = "outside: " + p
			}
			marked = append(marked, filepath.ToSlash(rel))
			return nil
		},
		file: func(*os.File, string) error { return nil },
	}}
	mk := m.newMarker(&xfer{id: "x"}, root+string(filepath.Separator))
	j := func(parts ...string) string { return filepath.Join(append([]string{root}, parts...)...) }
	mk.folders(j("a", "b", "c"))
	mk.folders(j("a", "b", "d"))
	mk.folders(j("a", "b"))
	mk.folders(j("a"))
	mk.folders(root)
	mk.folders(filepath.Dir(root))
	mk.folders(filepath.Join(filepath.Dir(root), "elsewhere", "x"))
	mk.folders(root + "x")
	mk.folders(j("e"))
	if want := []string{"a", "a/b", "a/b/c", "a/b/d", "e"}; !slices.Equal(marked, want) {
		t.Errorf("marked %q, want %q", marked, want)
	}

	var none *marker
	none.folders(j("a"))
	none.file(nil)
	none.item(j("a"))
	if mk := (&Manager{logf: t.Logf}).newMarker(&xfer{id: "x"}, root); (mk != nil) != quarantineSupported {
		t.Errorf("marker %v where quarantine is supported: %v", mk, quarantineSupported)
	}
}
