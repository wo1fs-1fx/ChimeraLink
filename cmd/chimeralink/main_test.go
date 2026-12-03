package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"chimeralink/internal/app"
	"chimeralink/internal/protocol"
	"chimeralink/internal/transfer"
	"chimeralink/internal/version"
)

const (
	idGaming = "4f2a9c1b00000000000000000000000000000000000000000000000000000000"
	idGamer  = "77aa000000000000000000000000000000000000000000000000000000000000"
	idNAS    = "abcd123400000000000000000000000000000000000000000000000000000000"
)

func peers() []app.PeerView {
	return []app.PeerView{
		{ID: idGaming, ShortID: "4F2A-9C1B", Name: "Gaming PC"},
		{ID: idGamer, ShortID: "77AA-0000", Name: "Gamer Laptop"},
		{ID: idNAS, ShortID: "ABCD-1234", Name: "NAS"},
	}
}

func TestResolveTarget(t *testing.T) {
	tests := []struct {
		target, want, err string
	}{
		{"Gaming PC", idGaming, ""},
		{"gaming pc", idGaming, ""},
		{"  NAS ", idNAS, ""},
		{"gaming", idGaming, ""},
		{"Gamer", idGamer, ""},
		{"Gam", "", "more than one device"},
		{"4F2A-9C1B", idGaming, ""},
		{"4f2a9c", idGaming, ""},
		{"77aa", idGamer, ""},
		{"abc", "", "no device named"},
		{"Printer", "", "Nearby: Gamer Laptop, Gaming PC, NAS"},
		{"", "", "no device given"},
	}
	for _, tc := range tests {
		p, err := resolveTarget(peers(), nil, tc.target)
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("resolveTarget(%q) = %v, %v; want error containing %q", tc.target, p.ID, err, tc.err)
			}
			continue
		}
		if err != nil || p.ID != tc.want {
			t.Errorf("resolveTarget(%q) = %q, %v; want %q", tc.target, p.ID, err, tc.want)
		}
	}
	dup := append(peers(), app.PeerView{ID: strings.Repeat("9", 64), ShortID: "9999-9999", Name: "NAS"})
	if _, err := resolveTarget(dup, nil, "nas"); !errors.Is(err, errAmbiguous) || !strings.Contains(err.Error(), "9999-9999") {
		t.Errorf("duplicate names: %v", err)
	}
	if _, err := resolveTarget(nil, nil, "x"); err == nil || !strings.Contains(err.Error(), "no ChimeraLink devices are visible") {
		t.Errorf("no peers: %v", err)
	}
}

func TestAddressTargets(t *testing.T) {
	for in, want := range map[string]bool{
		"192.168.1.40":       true,
		"192.168.1.40:47474": true,
		"nas.local:47474":    true,
		"localhost:5000":     true,
		"[::1]:80":           true,
		"Gaming PC":          false,
		"nas.local":          false, // tried as an address only when no device has that name
		"1.2.3.4:http":       false,
		"Gaming:PC":          false,
	} {
		if got := isAddressTarget(in); got != want {
			t.Errorf("isAddressTarget(%q) = %v, want %v", in, got, want)
		}
	}
	if !looksLikeHostname("nas.local") || looksLikeHostname("Gaming PC") || looksLikeHostname(".x") {
		t.Error("looksLikeHostname mismatch")
	}
}

func TestParseArgsInterspersed(t *testing.T) {
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	to := fs.String("to", "", "")
	clip := fs.Bool("clipboard", false, "")
	pos, err := parseArgs(fs, []string{"a.txt", "--to", "Gaming PC", "b.txt", "--clipboard", "--", "--weird-name"})
	if err != nil {
		t.Fatal(err)
	}
	if *to != "Gaming PC" || !*clip || !slices.Equal(pos, []string{"a.txt", "b.txt", "--weird-name"}) {
		t.Fatalf("to=%q clip=%v pos=%v", *to, *clip, pos)
	}
	fs2 := flag.NewFlagSet("t", flag.ContinueOnError)
	fs2.SetOutput(&bytes.Buffer{})
	fs2.String("to", "", "")
	if _, err := parseArgs(fs2, []string{"--nope"}); err == nil {
		t.Fatal("unknown flag accepted")
	}
	if _, err := parseArgs(fs2, []string{"--to"}); err == nil {
		t.Fatal("missing value accepted")
	}
}

func TestParseChimeraLinkURL(t *testing.T) {
	id := strings.Repeat("ab", 16)
	ok := map[string][2]string{
		"chimeralink://open":                          {"open", ""},
		"CHIMERALINK://open/":                         {"open", ""},
		"chimeralink:open":                            {"open", ""},
		"chimeralink://reveal/" + id:                  {"reveal", id},
		"chimeralink://reveal/" + strings.ToUpper(id): {"reveal", id},
	}
	for in, want := range ok {
		action, got, err := parseChimeraLinkURL(in)
		if err != nil || action != want[0] || got != want[1] {
			t.Errorf("parseChimeraLinkURL(%q) = %q %q %v", in, action, got, err)
		}
	}
	for _, in := range []string{"https://x", "chimeralink://reveal/123", "chimeralink://delete/" + id, "chimeralink://reveal/" + id + "/x"} {
		if _, _, err := parseChimeraLinkURL(in); err == nil {
			t.Errorf("parseChimeraLinkURL(%q) accepted", in)
		}
	}
}

func TestPickPending(t *testing.T) {
	list := []transfer.Snapshot{
		{ID: "aaaa1111" + strings.Repeat("0", 24), Direction: transfer.Incoming, State: transfer.StatePending},
		{ID: "aaaa2222" + strings.Repeat("0", 24), Direction: transfer.Incoming, State: transfer.StatePending},
		{ID: "bbbb0000" + strings.Repeat("0", 24), Direction: transfer.Incoming, State: transfer.StateDone},
		{ID: "cccc0000" + strings.Repeat("0", 24), Direction: transfer.Outgoing, State: transfer.StateWaiting},
	}
	if got, err := pickPending(list, "AAAA1"); err != nil || got.ID != list[0].ID {
		t.Errorf("unique prefix: %v %v", got.ID, err)
	}
	for _, p := range []string{"aaaa", "bbbb", "cccc", ""} {
		if _, err := pickPending(list, p); err == nil {
			t.Errorf("pickPending(%q) should fail", p)
		}
	}
}

func TestWantsConsole(t *testing.T) {
	cases := map[string]bool{
		"":                       false,
		"--background":           false,
		"--config-dir /x":        false,
		"--config-dir /x send a": true,
		"serve --shell=mac":      false,
		"serve --headless":       true,
		"devices":                true,
		"--verbose":              true,
		"version":                true,
		"/some/dropped/file.txt": true,
	}
	for in, want := range cases {
		if got := wantsConsole(strings.Fields(in)); got != want {
			t.Errorf("wantsConsole(%q) = %v, want %v", in, got, want)
		}
	}
}

// runCLI runs a command line with fake OS integration that behaves like macOS (the
// launcher hands off with POST /show), whatever the test host is.
func runCLI(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	c, out, errOut, _ := newTestCLI(t, "darwin")
	code := c.run(args)
	return code, out.String(), errOut.String()
}

func TestVersionAndUsage(t *testing.T) {
	code, out, _ := runCLI(t, "version")
	if code != 0 || !strings.Contains(out, version.Version) || !strings.Contains(out, "protocol 1") {
		t.Fatalf("version = %d %q", code, out)
	}
	if code, out, _ := runCLI(t, "help"); code != 0 || !strings.Contains(out, "chimeralink send") {
		t.Fatalf("help = %d %q", code, out)
	}
	if code, _, errOut := runCLI(t, "frobnicate"); code != exitUsage || !strings.Contains(errOut, `unknown command "frobnicate"`) {
		t.Fatalf("unknown command = %d %q", code, errOut)
	}
	if code, _, _ := runCLI(t, "--bogus"); code != exitUsage {
		t.Fatalf("unknown global flag = %d", code)
	}
}

// TestUsageDescriptionsLineUp: in "chimeralink help", every description, every wrapped
// line of one and the description of the global option start in the same column.
func TestUsageDescriptionsLineUp(t *testing.T) {
	_, out, _ := runCLI(t, "help")
	col := len("  chimeralink config set KEY VALUE   ")
	n := 0
	for _, line := range strings.Split(out, "\n") {
		if w := utf8.RuneCountInString(line); w > 88 {
			t.Errorf("line of %d columns (at most 88, so that it fits a terminal with the rest): %q", w, line)
		}
		if !strings.HasPrefix(line, "  ") {
			continue // the title, headings and blank lines
		}
		start := -1
		if text := strings.TrimLeft(line, " "); len(line)-len(text) > 2 {
			start = len(line) - len(text) // a wrapped line of a description
		} else if i := strings.Index(line[2:], "  "); i >= 0 {
			rest := line[2+i:]
			start = 2 + i + len(rest) - len(strings.TrimLeft(rest, " "))
		} // else a command too long for the column: its description is on the next line
		if start >= 0 {
			n++
			if start != col {
				t.Errorf("description starts in column %d, not %d: %q", start, col, line)
			}
		}
	}
	if n < 30 {
		t.Errorf("only %d description lines in:\n%s", n, out)
	}
}

func TestSendArgumentErrors(t *testing.T) {
	dir := t.TempDir()
	tests := [][]string{
		{"--config-dir", dir, "send"},
		{"--config-dir", dir, "send", "--text", "hi"},
		{"--config-dir", dir, "send", "--to", "PC", "--text", "hi", "--clipboard"},
		{"--config-dir", dir, "send", "--to", "PC", "--text", "   "},
		{"--config-dir", dir, "send", "--to", "PC", filepath.Join(dir, "missing.txt")},
		{"--config-dir", dir, "serve", "--receive", "sometimes"},
		{"--config-dir", dir, "serve", "--shell", "win"},
		{"--config-dir", dir, "serve", "--extra-target", "nohost"},
	}
	for _, args := range tests {
		if code, _, errOut := runCLI(t, args...); code != exitUsage || errOut == "" {
			t.Errorf("%v = %d %q, want usage error", args[2:], code, errOut)
		}
	}
}

func TestCommandsNeedRunningInstance(t *testing.T) {
	dir := t.TempDir()
	for _, args := range [][]string{{"accept", "abcd"}, {"decline", "abcd"}, {"trust", "PC"}, {"untrust", "PC"}, {"status"}, {"open"}, {"quit"}} {
		code, _, errOut := runCLI(t, append([]string{"--config-dir", dir}, args...)...)
		if code != exitFail || !strings.Contains(errOut, "ChimeraLink is not running") {
			t.Errorf("%v = %d %q", args, code, errOut)
		}
	}
	code, _, errOut := runCLI(t, "--config-dir", dir, "open-url", "chimeralink://reveal/"+strings.Repeat("ab", 16))
	if code != exitFail || !strings.Contains(errOut, "ChimeraLink is not running") {
		t.Errorf("open-url reveal = %d %q", code, errOut)
	}
}

// fakeLaunchCode is the window launch code the fake instance hands out.
const fakeLaunchCode = "fakeLaunchCode0123456A"

// fakeInstance imitates a running ChimeraLink's local API. Like a real core it holds the
// config directory's core lock: clients only contact a core that holds it.
type fakeInstance struct {
	t     *testing.T
	dir   string
	srv   *httptest.Server
	token string

	mu       sync.Mutex
	lock     *app.FileLock // the core lock (nil while "stopped")
	calls    []string
	staged   [][]string
	sent     []app.SendRequest
	state    app.State
	accepted map[string]bool
	trusted  map[string]bool
	after    []string // SSE frames sent after "hello"
}

func startFakeInstance(t *testing.T, dir string) *fakeInstance {
	t.Helper()
	f := &fakeInstance{t: t, token: strings.Repeat("ab", 32), accepted: map[string]bool{}, trusted: map[string]bool{}}
	f.state = app.State{Peers: peers(), Transfers: []transfer.Snapshot{}}
	f.state.Self.Name = "Fake Mac"
	f.state.Env.Version = "9.9.9"
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/local/ping", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, app.PingResponse{OK: true, PID: 4242, Version: "9.9.9"})
	})
	mux.HandleFunc("GET /api/local/state", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		writeTestJSON(w, f.state)
	})
	mux.HandleFunc("POST /api/local/stage", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Paths []string }
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		f.staged = append(f.staged, req.Paths)
		f.mu.Unlock()
		v := app.StagedView{Paths: req.Paths}
		for _, p := range req.Paths {
			v.Items = append(v.Items, protocol.ItemSummary{Name: filepath.Base(p), Files: 1})
		}
		writeTestJSON(w, v)
	})
	mux.HandleFunc("POST /api/local/send", func(w http.ResponseWriter, r *http.Request) {
		var req app.SendRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		f.sent = append(f.sent, req)
		f.mu.Unlock()
		writeTestJSON(w, map[string]string{"transfer_id": strings.Repeat("ef", 16)})
	})
	mux.HandleFunc("GET /api/local/events", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		f.mu.Lock()
		hello, _ := json.Marshal(f.state)
		frames := slices.Clone(f.after)
		f.mu.Unlock()
		fmt.Fprintf(w, "event: hello\ndata: %s\n\n: ping\n\n", hello)
		for _, fr := range frames {
			fmt.Fprint(w, fr)
		}
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	mux.HandleFunc("POST /api/local/transfers/{id}/accept", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Trust bool }
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		f.accepted[r.PathValue("id")] = req.Trust
		f.mu.Unlock()
		writeTestJSON(w, struct{}{})
	})
	mux.HandleFunc("POST /api/local/devices/{id}/trust", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Trusted bool }
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		f.trusted[r.PathValue("id")] = req.Trusted
		f.mu.Unlock()
		writeTestJSON(w, struct{}{})
	})
	mux.HandleFunc("POST /api/local/show", func(w http.ResponseWriter, r *http.Request) { writeTestJSON(w, struct{}{}) })
	// A window launch code: the address for a browser's command line.
	mux.HandleFunc("POST /api/local/launch", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, map[string]string{"url": "http://" + r.Host + "/#code=" + fakeLaunchCode})
	})
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-ChimeraLink-Token") != f.token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		f.mu.Lock()
		f.calls = append(f.calls, r.Method+" "+r.URL.Path)
		f.mu.Unlock()
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(f.srv.Close)
	f.dir = dir
	f.holdCoreLock(true)
	t.Cleanup(func() { f.holdCoreLock(false) })
	port := f.srv.Listener.Addr().(*net.TCPAddr).Port
	info, _ := json.Marshal(app.RuntimeInfo{PID: 4242, UIPort: port, Token: f.token, Version: "9.9.9", StartedAt: time.Now()})
	if err := os.WriteFile(filepath.Join(dir, "runtime.json"), info, 0o600); err != nil {
		t.Fatal(err)
	}
	return f
}

// holdCoreLock takes (a core starts) or releases (it stops) the core lock of the fake
// instance's config directory. It may run on any goroutine.
func (f *fakeInstance) holdCoreLock(hold bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case hold && f.lock == nil:
		l, err := app.TryLockFile(filepath.Join(f.dir, coreLockFile))
		if err != nil {
			f.t.Errorf("taking the core lock: %v", err)
			return
		}
		f.lock = l
	case !hold && f.lock != nil:
		f.lock.Release()
		f.lock = nil
	}
}

func writeTestJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// recorded returns copies of what the fake instance received.
func (f *fakeInstance) recorded() (calls []string, staged [][]string, sent []app.SendRequest, accepted, trusted map[string]bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls), slices.Clone(f.staged), slices.Clone(f.sent), maps.Clone(f.accepted), maps.Clone(f.trusted)
}

func (f *fakeInstance) called(call string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Contains(f.calls, call)
}

func TestSendWithoutTargetHandsOff(t *testing.T) {
	dir := t.TempDir()
	f := startFakeInstance(t, dir)
	file := filepath.Join(t.TempDir(), "hello.txt")
	if err := os.WriteFile(file, []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := runCLI(t, "--config-dir", dir, "send", file)
	if code != 0 {
		t.Fatalf("send = %d %q %q", code, out, errOut)
	}
	calls, staged, _, _, _ := f.recorded()
	if len(staged) != 1 || !slices.Equal(staged[0], []string{file}) || !f.called("POST /api/local/show") {
		t.Fatalf("staged %v, calls %v", staged, calls)
	}
	if !strings.Contains(out, "Added hello.txt to ChimeraLink") {
		t.Fatalf("output = %q", out)
	}
	// Plain "chimeralink" shows the running window instead of starting a second app.
	code, _, _ = runCLI(t, "--config-dir", dir)
	if calls, _, _, _, _ := f.recorded(); code != 0 || strings.Count(strings.Join(calls, ","), "POST /api/local/show") != 2 {
		t.Fatalf("second launch = %d, calls %v", code, calls)
	}
	// Headless serve refuses to start next to a running instance.
	if code, _, errOut := runCLI(t, "--config-dir", dir, "serve", "--headless"); code != exitFail || !strings.Contains(errOut, "already running (pid 4242)") {
		t.Fatalf("serve --headless = %d %q", code, errOut)
	}
}

func TestSendToDeviceThroughRunningInstance(t *testing.T) {
	dir := t.TempDir()
	f := startFakeInstance(t, dir)
	id := strings.Repeat("ef", 16)
	ref := transfer.PeerRef{ID: idGaming, Name: "Gaming PC"}
	items := []protocol.ItemSummary{{Name: "hello.txt", Files: 1, Size: 2}}
	waiting, _ := json.Marshal(transfer.Snapshot{ID: id, Direction: transfer.Outgoing, State: transfer.StateWaiting, Peer: ref, Items: items, VerifyCode: "123 456"})
	done, _ := json.Marshal(transfer.Snapshot{ID: id, Direction: transfer.Outgoing, State: transfer.StateDone, Peer: ref, Items: items, DoneBytes: 2, TotalBytes: 2})
	f.after = []string{"event: transfer\ndata: " + string(waiting) + "\n\n", "event: transfer\ndata: " + string(done) + "\n\n"}
	file := filepath.Join(t.TempDir(), "hello.txt")
	if err := os.WriteFile(file, []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := runCLI(t, "--config-dir", dir, "send", file, "--to", "gaming")
	if code != 0 {
		t.Fatalf("send = %d %q %q", code, out, errOut)
	}
	if _, _, sent, _, _ := f.recorded(); len(sent) != 1 || sent[0].PeerID != idGaming || !slices.Equal(sent[0].Paths, []string{file}) {
		t.Fatalf("sent = %+v", sent)
	}
	if !strings.Contains(out, "Waiting for Gaming PC to accept hello.txt... (verification code 123 456)") ||
		!strings.Contains(out, "Sent hello.txt to Gaming PC.") {
		t.Fatalf("output = %q", out)
	}

	declined, _ := json.Marshal(transfer.Snapshot{ID: id, Direction: transfer.Outgoing, State: transfer.StateDeclined, Peer: ref, Items: items, Reason: "not receiving"})
	f.mu.Lock()
	f.after = []string{"event: transfer\ndata: " + string(declined) + "\n\n"}
	f.mu.Unlock()
	code, _, errOut = runCLI(t, "--config-dir", dir, "send", "--to", "4F2A-9C1B", "--text", "hello there")
	if code != exitFail || !strings.Contains(errOut, "Gaming PC declined: not receiving") {
		t.Fatalf("declined send = %d %q", code, errOut)
	}
	_, _, sent, _, _ := f.recorded()
	if last := sent[len(sent)-1]; last.Text == nil || *last.Text != "hello there" {
		t.Fatalf("text request = %+v", last)
	}
	if code, _, errOut := runCLI(t, "--config-dir", dir, "send", "--to", "Gam", file); code != exitFail || !strings.Contains(errOut, "more than one device") {
		t.Fatalf("ambiguous = %d %q", code, errOut)
	}
}

func TestDevicesAcceptTrustStatus(t *testing.T) {
	dir := t.TempDir()
	f := startFakeInstance(t, dir)
	code, out, _ := runCLI(t, "--config-dir", dir, "devices", "--json")
	var got []app.PeerView
	if code != 0 || json.Unmarshal([]byte(out), &got) != nil || len(got) != 3 {
		t.Fatalf("devices --json = %d %q", code, out)
	}
	if code, out, _ := runCLI(t, "--config-dir", dir, "devices"); code != 0 || !strings.Contains(out, "Gaming PC") || !strings.Contains(out, "4F2A-9C1B") {
		t.Fatalf("devices = %d %q", code, out)
	}

	pendingID := "abcd" + strings.Repeat("0", 28)
	f.mu.Lock()
	f.state.Transfers = []transfer.Snapshot{{ID: pendingID, Direction: transfer.Incoming, State: transfer.StatePending, Kind: protocol.KindText, Peer: transfer.PeerRef{Name: "NAS"}}}
	f.mu.Unlock()
	code, out, errOut := runCLI(t, "--config-dir", dir, "accept", "ABCD", "--trust")
	if _, _, _, accepted, _ := f.recorded(); code != 0 || !accepted[pendingID] || !strings.Contains(out, "Accepted a text snippet from NAS.") {
		t.Fatalf("accept = %d %q %q %v", code, out, errOut, accepted)
	}
	code, _, _ = runCLI(t, "--config-dir", dir, "trust", "nas")
	if _, _, _, _, trusted := f.recorded(); code != 0 || !trusted[idNAS] {
		t.Fatalf("trust = %d %v", code, trusted)
	}
	if code, out, _ := runCLI(t, "--config-dir", dir, "status"); code != 0 || !strings.Contains(out, "ChimeraLink 9.9.9 is running (pid 4242)") {
		t.Fatalf("status = %d %q", code, out)
	}
	// "status" shows this device's 80-bit fingerprint from its device ID, like "trust":
	// what other devices show for it, whatever the core sends (an older core sends a
	// shorter one, or none). Only without a usable ID does it show the core's.
	for _, fromCore := range []string{"9A9A 9A9A 9A9A 9A9A 9A9A", "9A9A 9A9A 9A9A 9A9A", ""} {
		f.mu.Lock()
		f.state.Self.ID, f.state.Self.Fingerprint = strings.Repeat("9a", 32), fromCore
		f.mu.Unlock()
		if code, out, _ := runCLI(t, "--config-dir", dir, "status"); code != 0 || !strings.Contains(out, "\nFingerprint: 9A9A 9A9A 9A9A 9A9A 9A9A\n") {
			t.Fatalf("status with the core's fingerprint %q = %d %q", fromCore, code, out)
		}
	}
	f.mu.Lock()
	f.state.Self.ID, f.state.Self.Fingerprint = "", "1234 5678 9ABC DEF0 1234"
	f.mu.Unlock()
	if code, out, _ := runCLI(t, "--config-dir", dir, "status"); code != 0 || !strings.Contains(out, "\nFingerprint: 1234 5678 9ABC DEF0 1234\n") {
		t.Fatalf("status without an ID = %d %q", code, out)
	}
}

// TestDevicesWaitFlag: "devices -h" describes --wait as a duration and shows no made-up
// default for it; --wait takes a duration (a running ChimeraLink is asked after that
// long), and anything else is a usage error.
func TestDevicesWaitFlag(t *testing.T) {
	code, _, help := runCLI(t, "devices", "-h")
	if code != exitOK || !strings.Contains(help, "-wait duration") || !strings.Contains(help, "(default: 3s when ChimeraLink is not running)") {
		t.Errorf("devices -h = %d:\n%s", code, help)
	}
	if strings.Contains(help, "-1ns") || strings.Contains(help, "running) (default") {
		t.Errorf("devices -h shows a made-up default for --wait:\n%s", help)
	}

	dir := t.TempDir()
	startFakeInstance(t, dir)
	start := time.Now()
	code, out, _ := runCLI(t, "--config-dir", dir, "devices", "--wait", "300ms", "--json")
	if took := time.Since(start); code != 0 || took < 300*time.Millisecond || !strings.Contains(out, "Gaming PC") {
		t.Errorf("devices --wait 300ms = %d after %v: %q", code, took, out)
	}
	if code, _, errOut := runCLI(t, "--config-dir", dir, "devices", "--wait", "soon"); code != exitUsage || !strings.Contains(errOut, `invalid value "soon" for flag -wait`) {
		t.Errorf("devices --wait soon = %d %q", code, errOut)
	}
}

// TestNoCoreLockNoCore: after a core stopped (a crash, an update) its runtime.json
// may still name a UI port that another program has taken and answers on like a core.
// No core holds the core lock then, so a restarting "serve" (every mode) starts
// instead of exiting with "ChimeraLink is already running", the launcher starts the app,
// and other commands say that ChimeraLink isn't running: that program gets no request, so
// never the UI token.
func TestNoCoreLockNoCore(t *testing.T) {
	dir := t.TempDir()
	var mu sync.Mutex
	var got []string
	squatter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = append(got, r.Method+" "+r.URL.Path+" token="+r.Header.Get("X-ChimeraLink-Token"))
		mu.Unlock()
		writeTestJSON(w, app.PingResponse{OK: true, PID: 4242, Version: "9.9.9"})
	}))
	defer squatter.Close()
	port := squatter.Listener.Addr().(*net.TCPAddr).Port
	info, _ := json.Marshal(app.RuntimeInfo{PID: 4242, UIPort: port, Token: strings.Repeat("cd", 32), Version: "9.9.9", StartedAt: time.Now()})
	if err := os.WriteFile(filepath.Join(dir, "runtime.json"), info, 0o600); err != nil {
		t.Fatal(err)
	}

	for _, args := range [][]string{{"serve", "--headless"}, {"serve"}, {"serve", "--shell=mac"}, {"--background"}} {
		c, _, errOut, f := newTestCLI(t, "linux")
		f.set(func(o *fakeOS) { o.session = true })
		if code := c.run(append([]string{"--config-dir", dir}, args...)); code != exitOK || len(f.snapshot().cores) != 1 || errOut.String() != "" {
			t.Errorf("%v = %d %q, cores started %d", args, code, errOut.String(), len(f.snapshot().cores))
		}
	}
	for _, args := range [][]string{{"status"}, {"trust", "nas"}, {"open"}, {"quit"}} {
		if code, _, errOut := runCLI(t, append([]string{"--config-dir", dir}, args...)...); code != exitFail || errOut != "chimeralink: ChimeraLink is not running\n" {
			t.Errorf("%v = %d %q", args, code, errOut)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 0 {
		t.Fatalf("the program on the old UI port got %d requests, first %v", len(got), got[:min(len(got), 3)])
	}
}

// TestCoreLockFile: the lock lockCore takes is the core lock that app.CoreLockHeld
// checks (the one every full core holds).
func TestCoreLockFile(t *testing.T) {
	dir := t.TempDir()
	l, err := lockCore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, held := app.CoreLockHeld(dir); !held {
		t.Fatalf("app.CoreLockHeld doesn't see %s", filepath.Join(dir, coreLockFile))
	}
	l.Release()
	if _, held := app.CoreLockHeld(dir); held {
		t.Fatal("still held after Release")
	}
}
