package config

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"chimeralink/internal/protocol"
)

// dirListing returns name → size+mtime of every entry in dir (empty if dir is missing).
func dirListing(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return out
		}
		t.Fatal(err)
	}
	for _, e := range entries {
		fi, err := e.Info()
		if err != nil {
			t.Fatal(err)
		}
		out[e.Name()] = fmt.Sprintf("%s/%d", fi.ModTime(), fi.Size())
	}
	return out
}

func TestOpenReadOnlyMissingDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "never-created")
	st, err := OpenReadOnly(dir, testDefaults(t))
	if err != nil {
		t.Fatal(err)
	}
	if !st.ReadOnly() || st.Get().DeviceName != "Test Device" || st.Get().ReceiveMode != protocol.ReceiveEveryone {
		t.Fatalf("read-only defaults: %+v", st.Get())
	}
	changed := 0
	st.OnChange(func(old, cur Settings) { changed++ })
	got, err := st.Update(func(s *Settings) { s.DeviceName = "In Memory" })
	if err != nil || got.DeviceName != "In Memory" || st.DeviceName() != "In Memory" || changed != 1 {
		t.Fatalf("update in memory: %+v %v (notified %d)", got, err, changed)
	}
	if _, err := st.Update(func(s *Settings) { s.ReceiveMode = "sometimes" }); err == nil {
		t.Fatal("read-only stores must still validate")
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("a read-only store created %s (%v)", dir, err)
	}
}

func TestOpenReadOnlyLoadsWithoutWriting(t *testing.T) {
	dir := t.TempDir()
	defaults := testDefaults(t)
	rw, err := Open(dir, defaults)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rw.Update(func(s *Settings) { s.DeviceName = "Saved Name"; s.Notifications = false }); err != nil {
		t.Fatal(err)
	}
	before := dirListing(t, dir)
	ro, err := OpenReadOnly(dir, defaults)
	if err != nil {
		t.Fatal(err)
	}
	if s := ro.Get(); s.DeviceName != "Saved Name" || s.Notifications {
		t.Fatalf("read-only store did not load the file: %+v", s)
	}
	if _, err := ro.Update(func(s *Settings) { s.DeviceName = "Not Saved" }); err != nil {
		t.Fatal(err)
	}
	if err := ro.AddManual("192.168.1.40"); err != nil {
		t.Fatal(err)
	}
	if after := dirListing(t, dir); len(after) != len(before) {
		t.Fatalf("files changed: before %v, after %v", before, after)
	} else {
		for k, v := range before {
			if after[k] != v {
				t.Fatalf("%s changed (%s -> %s)", k, v, after[k])
			}
		}
	}
	again, err := Open(dir, defaults)
	if err != nil {
		t.Fatal(err)
	}
	if s := again.Get(); s.DeviceName != "Saved Name" || len(s.ManualPeers) != 0 {
		t.Fatalf("read-only changes reached the disk: %+v", s)
	}
}

func TestOpenReadOnlyLeavesCorruptFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, FileName)
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := OpenReadOnly(dir, testDefaults(t))
	if err != nil {
		t.Fatal(err)
	}
	if st.Get().DeviceName != "Test Device" {
		t.Fatalf("corrupt file must give the defaults: %+v", st.Get())
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "{not json" {
		t.Fatalf("corrupt file touched: %q %v", data, err)
	}
	if _, err := os.Stat(path + ".bad"); !os.IsNotExist(err) {
		t.Fatal("a read-only store must not move the corrupt file aside")
	}
}
