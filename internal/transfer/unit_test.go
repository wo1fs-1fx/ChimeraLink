package transfer

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"chimeralink/internal/protocol"
)

func TestCleanText(t *testing.T) {
	tests := []struct {
		in   string
		max  int
		want string
	}{
		{"Gaming PC", 64, "Gaming PC"},
		{"  spaced \t\n out  ", 64, "spaced out"},
		{"evil\u202eexe.txt", 64, "evilexe.txt"},
		{"bell\x07\x00x", 64, "bellx"},
		{"abcdef", 3, "abc…"},
		{"bad\xffutf8", 64, "badutf8"},
		{"", 64, ""},
		{"\u200b", 64, ""},
	}
	for _, tt := range tests {
		if got := cleanText(tt.in, tt.max); got != tt.want {
			t.Errorf("cleanText(%q, %d) = %q, want %q", tt.in, tt.max, got, tt.want)
		}
	}
	id := strings.Repeat("ab", 32)
	if got := displayName("  ", id); got != "device ABAB-ABAB" {
		t.Errorf("displayName(blank) = %q", got)
	}
	if got := displayName(strings.Repeat("x", 100), id); len([]rune(got)) != protocol.MaxDeviceNameRunes+1 {
		t.Errorf("displayName(long) has %d runes", len([]rune(got)))
	}
}

func TestTruncateText(t *testing.T) {
	s := strings.Repeat("é", 3000)
	got := truncateText(s, maxHistoryText)
	if len(got) > maxHistoryText || !strings.HasSuffix(got, "…") || !strings.HasPrefix(s, strings.TrimSuffix(got, "…")) {
		t.Errorf("truncateText: %d bytes", len(got))
	}
}

func TestValidToken(t *testing.T) {
	for _, tok := range []string{protocol.NewID(), "abc-DEF_123"} {
		if !validToken(tok) {
			t.Errorf("validToken(%q) = false", tok)
		}
	}
	for _, tok := range []string{"", "a b", "a&b=c", strings.Repeat("a", 300), "é"} {
		if validToken(tok) {
			t.Errorf("validToken(%q) = true", tok)
		}
	}
}

// TestThroughput512MiB measures loopback throughput (TLS, disk on both sides).
func TestThroughput512MiB(t *testing.T) {
	if testing.Short() {
		t.Skip("512 MiB transfer skipped in -short mode")
	}
	tn := newNet(t)
	a, b := tn.add("Alpha"), tn.add("Bravo")
	b.trust(a)
	const size = 512 << 20
	src := filepath.Join(a.root, "big.bin")
	f, err := os.Create(src)
	if err != nil {
		t.Fatal(err)
	}
	chunk := randBytes(t, 4<<20)
	for written := 0; written < size; written += len(chunk) {
		if _, err := f.Write(chunk); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	id, err := a.m.SendPaths(b.id.ID, []string{src})
	if err != nil {
		t.Fatal(err)
	}
	if s := b.waitTerminal(t, id); s.State != StateDone {
		t.Fatalf("receiver: %s %q", s.State, s.Reason)
	}
	elapsed := time.Since(start)
	if s := a.waitTerminal(t, id); s.State != StateDone {
		t.Fatalf("sender: %s %q", s.State, s.Reason)
	}
	fi, err := os.Stat(filepath.Join(b.dl, "big.bin"))
	if err != nil || fi.Size() != size {
		t.Fatalf("received file: %v", err)
	}
	var progress int
	for _, ev := range b.eventsFor(id) {
		if ev.Progress {
			progress++
		}
	}
	mbps := float64(size) / (1 << 20) / elapsed.Seconds()
	t.Logf("THROUGHPUT: 512 MiB over loopback TLS in %v = %.0f MiB/s (%d receiver progress events)", elapsed.Round(time.Millisecond), mbps, progress)
	if max := int(elapsed/progressInterval) + 2; progress > max {
		t.Errorf("%d progress events in %v; throttling allows at most %d", progress, elapsed, max)
	}
}
