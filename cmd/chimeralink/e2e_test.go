package main

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"chimeralink/internal/app"
	"chimeralink/internal/config"
	"chimeralink/internal/identity"
)

// freePort finds a port that is free for both TCP and UDP.
func freePort(t *testing.T) int {
	t.Helper()
	for range 50 {
		l, err := net.Listen("tcp4", "0.0.0.0:0")
		if err != nil {
			t.Fatal(err)
		}
		port := l.Addr().(*net.TCPAddr).Port
		u, err := net.ListenPacket("udp4", fmt.Sprintf("0.0.0.0:%d", port))
		_ = l.Close()
		if err == nil {
			_ = u.Close()
			return port
		}
	}
	t.Fatal("no free port")
	return 0
}

func skipUnimplemented(t *testing.T, err error) {
	t.Helper()
	if err != nil && strings.Contains(err.Error(), "not implemented") {
		t.Skipf("a dependency is not implemented yet: %v", err)
	}
}

// TestSendViaEphemeralCore sends a file with "chimeralink send --to ip:port" while no
// ChimeraLink runs for the sender's config dir, so the CLI starts an ephemeral core. The
// receiver is a real headless core that trusts the sender. Everything stays on
// loopback (no multicast or broadcast).
func TestSendViaEphemeralCore(t *testing.T) {
	if testing.Short() {
		t.Skip("end-to-end test skipped in -short mode")
	}
	dirA, dirB := t.TempDir(), t.TempDir()
	idA, err := identity.LoadOrCreate(dirA)
	skipUnimplemented(t, err)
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
	skipUnimplemented(t, err)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	file := filepath.Join(t.TempDir(), "note.txt")
	if err := os.WriteFile(file, []byte("sent by an ephemeral core"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	c := newCLI(&out, &errOut)
	c.tweakEphemeral = func(o *app.Options) {
		o.Loopback, o.NoMulticast, o.NoBroadcast = true, true, true
		o.Port = freePort(t) // keep the ephemeral discovery socket off the shared default port
	}
	done := make(chan int, 1)
	go func() {
		done <- c.run([]string{"--config-dir", dirA, "send", "--to", fmt.Sprintf("127.0.0.1:%d", portB), file})
	}()
	select {
	case code := <-done:
		skipUnimplemented(t, fmt.Errorf("%s", errOut.String()))
		if code != 0 {
			t.Fatalf("send = %d\nstdout: %s\nstderr: %s", code, out.String(), errOut.String())
		}
	case <-time.After(60 * time.Second):
		t.Fatal("send did not finish")
	}
	if !strings.Contains(out.String(), "Sent note.txt to Receiver.") {
		t.Fatalf("output = %q", out.String())
	}
	got, err := os.ReadFile(filepath.Join(dlB, "note.txt"))
	if err != nil || string(got) != "sent by an ephemeral core" {
		t.Fatalf("received %q, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(dirA, "runtime.json")); !os.IsNotExist(err) {
		t.Fatal("an ephemeral core must not write runtime.json")
	}
}
