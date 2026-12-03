package tray

import (
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"chimeralink/internal/protocol"
)

func TestTooltip(t *testing.T) {
	tests := []struct {
		mode protocol.ReceiveMode
		busy bool
		want string
	}{
		{protocol.ReceiveEveryone, false, "ChimeraLink — receiving from everyone"},
		{protocol.ReceiveTrusted, false, "ChimeraLink — receiving from trusted devices only"},
		{protocol.ReceiveOff, false, "ChimeraLink — receiving off"},
		{protocol.ReceiveOff, true, "ChimeraLink — transferring…"},
		{"", false, "ChimeraLink — receiving from everyone"},
	}
	for _, tt := range tests {
		if got := tooltip(tt.mode, tt.busy); got != tt.want {
			t.Errorf("tooltip(%q, %v) = %q, want %q", tt.mode, tt.busy, got, tt.want)
		}
	}
}

func TestNormalizeMode(t *testing.T) {
	for in, want := range map[protocol.ReceiveMode]protocol.ReceiveMode{
		protocol.ReceiveEveryone: protocol.ReceiveEveryone,
		protocol.ReceiveTrusted:  protocol.ReceiveTrusted,
		protocol.ReceiveOff:      protocol.ReceiveOff,
		"":                       protocol.ReceiveEveryone,
		"bogus":                  protocol.ReceiveEveryone,
	} {
		if got := normalizeMode(in); got != want {
			t.Errorf("normalizeMode(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSupportedPerOS(t *testing.T) {
	switch runtime.GOOS {
	case "windows":
		if !Supported() {
			t.Fatal("Supported() = false on Windows")
		}
	case "linux":
		// Depends on the session bus; just make sure it does not panic.
		_ = Supported()
	default:
		if Supported() {
			t.Fatalf("Supported() = true on %s", runtime.GOOS)
		}
	}
}

func TestSpawn(t *testing.T) {
	spawn(nil)
	spawn(func() { panic("callback bug") }) // must not crash the process
	ran := make(chan struct{})
	spawn(func() { close(ran) })
	select {
	case <-ran:
	case <-time.After(5 * time.Second):
		t.Fatal("callback did not run")
	}
}

// waitUntil polls cond for up to five seconds.
func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// returnsWithin reports whether done is closed within d.
func returnsWithin(done <-chan struct{}, d time.Duration) bool {
	select {
	case <-done:
		return true
	case <-time.After(d):
		return false
	}
}

// TestLifecycle exercises Run/Set*/Quit. Quit is one-shot for the process, so the
// whole lifecycle lives in this single test.
func TestLifecycle(t *testing.T) {
	if Supported() {
		t.Skip("a real tray icon would be shown")
	}
	// Before Run the setters are no-ops.
	SetReceiveMode(protocol.ReceiveOff)
	SetBusy(true)
	if m, b := snapshot(); m != "" || b {
		t.Fatalf("state changed before Run: %q %v", m, b)
	}

	done := make(chan struct{})
	go func() {
		Run(Callbacks{OnQuit: func() {}}, "bogus")
		close(done)
	}()
	waitUntil(t, "Run to start", func() bool {
		state.mu.Lock()
		defer state.mu.Unlock()
		return state.running
	})
	if m, _ := snapshot(); m != protocol.ReceiveEveryone {
		t.Fatalf("invalid initial mode stored as %q", m)
	}
	SetReceiveMode(protocol.ReceiveTrusted)
	SetBusy(true)
	if m, b := snapshot(); m != protocol.ReceiveTrusted || !b {
		t.Fatalf("state = %q %v", m, b)
	}
	if returnsWithin(done, 100*time.Millisecond) {
		t.Fatal("Run returned before Quit")
	}

	// A second Run blocks as well and also returns on Quit.
	done2 := make(chan struct{})
	go func() {
		Run(Callbacks{}, protocol.ReceiveOff)
		close(done2)
	}()
	if returnsWithin(done2, 50*time.Millisecond) {
		t.Fatal("second Run returned before Quit")
	}
	if m, _ := snapshot(); m != protocol.ReceiveTrusted {
		t.Fatalf("second Run changed the mode to %q", m)
	}

	var wg sync.WaitGroup
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			Quit()
		}()
	}
	wg.Wait()
	if !returnsWithin(done, 5*time.Second) || !returnsWithin(done2, 5*time.Second) {
		t.Fatal("Run did not return after Quit")
	}

	// After Quit, Run returns at once and the setters stay harmless.
	again := make(chan struct{})
	go func() {
		Run(Callbacks{}, protocol.ReceiveOff)
		close(again)
	}()
	if !returnsWithin(again, time.Second) {
		t.Fatal("Run after Quit blocked")
	}
	SetReceiveMode(protocol.ReceiveOff)
	SetBusy(false)
	Quit()
}

func TestCleanStatus(t *testing.T) {
	for in, want := range map[string]string{
		"":                                 "",
		"   ":                              "",
		"  ChimeraLink — not connected  ":  "ChimeraLink — not connected",
		"a\nb\tc\x00d\u0085e":              "a b c d e",
		"bad\xffutf8":                      "bad\uFFFDutf8",
		strings.Repeat("é", 120):           strings.Repeat("é", 120),
		strings.Repeat("é", 121):           strings.Repeat("é", 119) + "…",
		"ChimeraLink — 2 requests waiting": "ChimeraLink — 2 requests waiting",
	} {
		got := cleanStatus(in)
		if got != want {
			t.Errorf("cleanStatus(%q) = %q, want %q", in, got, want)
		}
		if n := utf8.RuneCountInString(got); n > maxStatusRunes {
			t.Errorf("cleanStatus(%q) has %d runes", in, n)
		}
	}
}

// TestSetStatus runs after TestLifecycle (Quit is final): SetStatus must keep working
// before Run, while running and after Quit, and "" restores the derived tooltip.
func TestSetStatus(t *testing.T) {
	defer SetStatus("")
	SetStatus("ChimeraLink — not connected\n")
	if got := currentTooltip(); got != "ChimeraLink — not connected" {
		t.Fatalf("tooltip = %q", got)
	}
	SetStatus("ChimeraLink — 1 request waiting")
	if got := currentTooltip(); got != "ChimeraLink — 1 request waiting" {
		t.Fatalf("tooltip = %q", got)
	}
	SetStatus(" ")
	if got, want := currentTooltip(), tooltip(snapshot()); got != want {
		t.Fatalf("tooltip after clearing = %q, want %q", got, want)
	}
}
