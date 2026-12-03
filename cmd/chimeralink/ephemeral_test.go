package main

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"chimeralink/internal/app"
	"chimeralink/internal/config"
	"chimeralink/internal/identity"
)

// snapshotDir records every file below dir (path → size and mtime).
func snapshotDir(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		out[rel] = fmt.Sprintf("%d %d", fi.Size(), fi.ModTime().UnixNano())
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// TestEphemeralSendLeavesConfigDirAlone sends with "send --to ip:port" while no
// core runs for the sender: the ephemeral core must not take the core lock or write
// config.json, history.json, runtime.json, ui-token or chimeralink.log, and must not
// remember the address it sent to.
func TestEphemeralSendLeavesConfigDirAlone(t *testing.T) {
	if testing.Short() {
		t.Skip("end-to-end test skipped in -short mode")
	}
	dirA, dirB := t.TempDir(), t.TempDir()
	idA, err := identity.LoadOrCreate(dirA)
	if err != nil {
		t.Fatal(err)
	}
	dlB := filepath.Join(t.TempDir(), "Downloads")
	defaults := config.Defaults()
	defaults.DeviceName, defaults.DownloadDir = "Receiver", dlB
	storeB, err := config.Open(dirB, defaults)
	if err != nil {
		t.Fatal(err)
	}
	if err := storeB.Trust(config.TrustedDevice{ID: idA.ID, Name: "Sender"}); err != nil {
		t.Fatal(err)
	}
	portB := freePort(t)
	b, err := app.New(app.Options{
		ConfigDir: dirB, Mode: app.ModeHeadless, Port: portB, UIPort: app.AnyPort,
		Loopback: true, NoMulticast: true, NoBroadcast: true, NoAutoScan: true,
		Stdout: io.Discard, Stderr: io.Discard,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	before := snapshotDir(t, dirA)
	file := writeTemp(t, "note.txt", "sent by an ephemeral core")
	c, out, errOut, _ := newTestCLI(t, "linux")
	c.tweakEphemeral = func(o *app.Options) {
		o.Loopback, o.NoMulticast, o.NoBroadcast = true, true, true
		o.Port = freePort(t)
	}
	done := make(chan int, 1)
	go func() {
		done <- c.run([]string{"--config-dir", dirA, "send", "--to", fmt.Sprintf("127.0.0.1:%d", portB), file})
	}()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("send = %d\nstdout: %s\nstderr: %s", code, out.String(), errOut.String())
		}
	case <-time.After(60 * time.Second):
		t.Fatal("send did not finish")
	}
	if !strings.Contains(out.String(), "Sent note.txt to Receiver.") || strings.Contains(out.String(), "0 files") {
		t.Fatalf("output = %q", out.String())
	}
	after := snapshotDir(t, dirA)
	for k, v := range after {
		if before[k] != v {
			t.Errorf("the ephemeral core wrote %s", k)
		}
	}
	if len(after) != len(before) {
		t.Errorf("files before %v, after %v", before, after)
	}
	if got, err := os.ReadFile(filepath.Join(dlB, "note.txt")); err != nil || string(got) != "sent by an ephemeral core" {
		t.Fatalf("received %q, %v", got, err)
	}
}
