//go:build darwin

package transfer

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// Everything received on macOS carries com.apple.quarantine, so Gatekeeper checks a
// received app or script before it runs, and ChimeraLink's own
// engineering.chimera.link.received with the same value, which cp and ditto keep on
// copies (scripts/install-macos.sh refuses what carries it).
func TestReceivedItemsAreQuarantined(t *testing.T) {
	tn := newNet(t)
	a, b := tn.add("Alpha"), tn.add("Bravo")
	b.trust(a)
	cmd := writeTestFile(t, filepath.Join(a.root, "Invoice.command"), []byte("#!/bin/sh\necho hi\n"), 0o755, time.Time{})
	folder := filepath.Join(a.root, "Report.app")
	writeTestFile(t, filepath.Join(folder, "Contents", "MacOS", "Report"), []byte("#!/bin/sh\n"), 0o755, time.Time{})
	writeTestFile(t, filepath.Join(folder, "Contents", "Info.plist"), []byte("<plist/>"), 0o644, time.Time{})
	if err := os.Mkdir(filepath.Join(folder, "Contents", "Resources"), 0o755); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	id, err := a.m.SendPaths(b.id.ID, []string{cmd, folder})
	if err != nil {
		t.Fatal(err)
	}
	if s := b.waitTerminal(t, id); s.State != StateDone {
		t.Fatalf("receiver: %s %q", s.State, s.Reason)
	}
	format := regexp.MustCompile(`^0081;([0-9a-f]{8});ChimeraLink;$`)
	for _, rel := range []string{
		"Invoice.command",
		"Report.app",
		"Report.app/Contents",
		"Report.app/Contents/Info.plist",
		"Report.app/Contents/MacOS",
		"Report.app/Contents/MacOS/Report",
		"Report.app/Contents/Resources",
	} {
		p := filepath.Join(b.dl, filepath.FromSlash(rel))
		values := map[string]string{}
		for _, name := range []string{"com.apple.quarantine", "engineering.chimera.link.received"} {
			buf := make([]byte, 256)
			n, err := unix.Lgetxattr(p, name, buf)
			if err != nil {
				t.Errorf("%s: no %s attribute: %v", rel, name, err)
				continue
			}
			values[name] = string(buf[:n])
			m := format.FindStringSubmatch(values[name])
			if m == nil {
				t.Errorf("%s: %s attribute %q", rel, name, buf[:n])
				continue
			}
			secs, _ := strconv.ParseInt(m[1], 16, 64)
			if when := time.Unix(secs, 0); when.Before(start.Truncate(time.Second)) || when.After(time.Now()) {
				t.Errorf("%s: %s set at %v (test ran from %v)", rel, name, when, start)
			}
		}
		if values["com.apple.quarantine"] != values["engineering.chimera.link.received"] {
			t.Errorf("%s: the attributes differ: %q", rel, values)
		}
	}
	// The sender's own files are not touched.
	for _, name := range markAttrs {
		if _, err := unix.Lgetxattr(cmd, name, make([]byte, 256)); err == nil {
			t.Errorf("the sent file got %s", name)
		}
	}
	// Folder mtimes and modes survive the marking.
	assertSameTree(t, folder, filepath.Join(b.dl, "Report.app"))
	assertSameTree(t, cmd, filepath.Join(b.dl, "Invoice.command"))
}

// Items carry the attribute from the moment
// they exist in the temporary folder, so when the last byte has been written there
// is nothing left to mark (no walk between the last byte and placing the items).
func TestQuarantinedWhileReceiving(t *testing.T) {
	tn := newNet(t)
	a, b := tn.add("Alpha"), tn.add("Bravo")
	b.trust(a)
	partial := filepath.Join(b.dl, partialDirName)
	var unmarked []string
	chunks := 0
	b.m.recvChunkHook = func() {
		chunks++
		entries, _ := os.ReadDir(partial)
		for _, e := range entries {
			root := filepath.Join(partial, e.Name())
			_ = filepath.WalkDir(root, func(p string, _ fs.DirEntry, err error) error {
				if err != nil || p == root {
					return nil
				}
				for _, name := range markAttrs {
					if _, err := unix.Lgetxattr(p, name, make([]byte, 256)); err != nil && !slices.Contains(unmarked, p) {
						unmarked = append(unmarked, p)
					}
				}
				return nil
			})
		}
	}
	src := filepath.Join(a.root, "Big.app")
	writeTestFile(t, filepath.Join(src, "Contents", "MacOS", "Big"), randBytes(t, 3*copyBufferSize), 0o755, time.Time{})
	writeTestFile(t, filepath.Join(src, "Contents", "Resources", "en.lproj", "x.strings"), randBytes(t, copyBufferSize/2), 0o644, time.Time{})
	writeTestFile(t, filepath.Join(src, "Contents", "Info.plist"), []byte("<plist/>"), 0o644, time.Time{})
	if err := os.MkdirAll(filepath.Join(src, "Contents", "Empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	id, err := a.m.SendPaths(b.id.ID, []string{src})
	if err != nil {
		t.Fatal(err)
	}
	bothDone(t, "transfer", a, b, id)
	if chunks < 4 {
		t.Fatalf("only %d chunks", chunks)
	}
	if len(unmarked) != 0 {
		t.Errorf("items without the attribute while receiving: %q", unmarked)
	}
	_ = filepath.WalkDir(filepath.Join(b.dl, "Big.app"), func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			t.Error(err)
			return nil
		}
		for _, name := range markAttrs {
			if _, err := unix.Lgetxattr(p, name, make([]byte, 256)); err != nil {
				t.Errorf("%s: no %s attribute: %v", p, name, err)
			}
		}
		return nil
	})
	assertSameTree(t, src, filepath.Join(b.dl, "Big.app"))
}

// quarantineFile marks the open file itself, with both attributes.
func TestQuarantineFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f.txt")
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	value := quarantineValue(time.Unix(0x6b106466, 0))
	if err := quarantineFile(f, value); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"com.apple.quarantine", "engineering.chimera.link.received"} {
		buf := make([]byte, 256)
		n, err := unix.Lgetxattr(p, name, buf)
		if err != nil || string(buf[:n]) != "0081;6b106466;ChimeraLink;" {
			t.Errorf("%s: %q, %v", name, buf[:max(n, 0)], err)
		}
	}
}

// quarantine marks a file, a folder and a symbolic link itself (not what the link points
// to), with both attributes.
func TestQuarantinePath(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "f.txt")
	writeTestFile(t, file, []byte("x"), 0o644, time.Time{})
	folder := filepath.Join(dir, "folder")
	if err := os.Mkdir(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink("f.txt", link); err != nil {
		t.Fatal(err)
	}
	value := quarantineValue(time.Unix(0x6b106466, 0))
	for _, p := range []string{folder, link} {
		if err := quarantine(p, value); err != nil {
			t.Fatal(err)
		}
		for _, name := range markAttrs {
			buf := make([]byte, 256)
			n, err := unix.Lgetxattr(p, name, buf)
			if err != nil || string(buf[:n]) != value {
				t.Errorf("%s: %s %q, %v", filepath.Base(p), name, buf[:max(n, 0)], err)
			}
		}
	}
	for _, name := range markAttrs {
		if _, err := unix.Lgetxattr(file, name, make([]byte, 256)); err == nil {
			t.Errorf("marking the link set %s on the file it points to", name)
		}
	}
}
