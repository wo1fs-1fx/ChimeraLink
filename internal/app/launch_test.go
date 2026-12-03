package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"chimeralink/internal/platform"
)

// redeemCode posts a launch code to /api/local/redeem without the token.
func (e *testEnv) redeemCode(code string, opts ...func(*http.Request)) (int, string, http.Header) {
	e.t.Helper()
	status, body, h := e.request("POST", "/api/local/redeem", map[string]string{"code": code}, append([]func(*http.Request){noToken}, opts...)...)
	return status, string(body), h
}

// launchCodeOf returns the code of a launch URL of e's core ("" if u isn't one).
func (e *testEnv) launchCodeOf(u string) string {
	code, ok := strings.CutPrefix(u, fmt.Sprintf("http://127.0.0.1:%d/#code=", e.a.uiPort))
	if !ok || !validLaunchCode(code) {
		return ""
	}
	return code
}

// A window gets a single-use code, never the token.
func TestLaunchAndRedeem(t *testing.T) {
	e := newTestEnv(t, ModeHeadless)
	port := strconv.Itoa(e.a.uiPort)

	if code, body, _ := e.request("POST", "/api/local/launch", nil, noToken); code != 401 {
		t.Fatalf("launch without the token = %d %s, want 401", code, body)
	}
	status, body, h := e.request("POST", "/api/local/launch", nil)
	var lr launchResponse
	if status != 200 || json.Unmarshal(body, &lr) != nil || h.Get("Cache-Control") != "no-store" {
		t.Fatalf("launch = %d %s %v", status, body, h)
	}
	code := e.launchCodeOf(lr.URL)
	if code == "" || len(code) != 22 || strings.Contains(lr.URL, e.a.token) {
		t.Fatalf("launch URL = %q", lr.URL)
	}

	// Host and Origin checks still apply, and a refused attempt doesn't use the code up.
	for name, opt := range map[string]func(*http.Request){
		"foreign host":   withHost("evil.example:" + port),
		"rebinding host": withHost("127.0.0.1.evil.example:" + port),
		"foreign origin": withHeader("Origin", "http://evil.example"),
		"null origin":    withHeader("Origin", "null"),
	} {
		if status, body, _ := e.redeemCode(code, opt); status != 403 || strings.Contains(body, e.a.token) {
			t.Errorf("%s: redeem = %d %s, want 403", name, status, body)
		}
	}
	// No token needed; the window's own origin is fine.
	status, rbody, h := e.redeemCode(code, withHeader("Origin", "http://127.0.0.1:"+port))
	var rr redeemResponse
	if status != 200 || json.Unmarshal([]byte(rbody), &rr) != nil || rr.Token != e.a.token || h.Get("Cache-Control") != "no-store" {
		t.Fatalf("redeem = %d %s %v", status, rbody, h)
	}
	// Single use.
	status, rbody, _ = e.redeemCode(code)
	var er struct{ Error string }
	if status != 403 || json.Unmarshal([]byte(rbody), &er) != nil || er.Error != "This link has expired. Open ChimeraLink again." {
		t.Fatalf("second redeem = %d %s", status, rbody)
	}
	// Unknown or malformed codes, other methods, bad bodies.
	for _, c := range []string{strings.Repeat("A", 22), "", " ", "../../../etc/passwd", e.a.token, strings.Repeat("A", 23)} {
		if status, rbody, _ := e.redeemCode(c); status != 403 || strings.Contains(rbody, e.a.token) {
			t.Errorf("redeem %q = %d %s, want 403", c, status, rbody)
		}
	}
	if code, body, _ := e.request("POST", "/api/local/redeem", "{", noToken); code != 400 {
		t.Errorf("bad JSON = %d %s", code, body)
	}
	if code, _, _ := e.request("POST", "/api/local/redeem", `{"code":"`+strings.Repeat("A", maxRedeemBody)+`"}`, noToken); code != 413 {
		t.Errorf("large body = %d, want 413", code)
	}
	if code, body, _ := e.request("GET", "/api/local/redeem", nil, noToken); code != 401 || strings.Contains(string(body), e.a.token) {
		t.Errorf("GET redeem = %d %s, want 401", code, body)
	}
}

func TestLaunchCodesExpireAndAreCapped(t *testing.T) {
	e := newTestEnv(t, ModeHeadless)
	var clockMu sync.Mutex
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	advance := func(d time.Duration) { clockMu.Lock(); now = now.Add(d); clockMu.Unlock() }
	e.a.launch.mu.Lock()
	e.a.launch.now = func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return now }
	e.a.launch.mu.Unlock()
	launch := func() string {
		t.Helper()
		var lr launchResponse
		e.call("POST", "/api/local/launch", nil, 200, &lr)
		return e.launchCodeOf(lr.URL)
	}

	c1 := launch()
	advance(59 * time.Second)
	if status, body, _ := e.redeemCode(c1); status != 200 {
		t.Fatalf("redeem after 59 s = %d %s", status, body)
	}
	c2 := launch()
	advance(60 * time.Second)
	if status, _, _ := e.redeemCode(c2); status != 403 {
		t.Fatalf("redeem after 60 s = %d, want 403", status)
	}

	// At most 16 outstanding: the oldest is dropped.
	codes := make([]string, 17)
	for i := range codes {
		codes[i] = launch()
	}
	if status, _, _ := e.redeemCode(codes[0]); status != 403 {
		t.Fatalf("the 17th code must drop the oldest, redeem = %d", status)
	}
	for i, c := range codes[1:] {
		if status, body, _ := e.redeemCode(c); status != 200 {
			t.Fatalf("code %d: redeem = %d %s", i+1, status, body)
		}
	}
	// Expired codes don't count.
	for range 16 {
		launch()
	}
	advance(61 * time.Second)
	launch()
	e.a.launch.mu.Lock()
	n := len(e.a.launch.codes)
	e.a.launch.mu.Unlock()
	if n != 1 {
		t.Fatalf("%d codes kept, want only the live one", n)
	}
}

func TestLocalClientLaunchURL(t *testing.T) {
	e := newTestEnv(t, ModeHeadless)
	c := NewLocalClient(e.a.uiPort, e.a.token)
	defer c.Close()
	u, err := c.LaunchURL(t.Context())
	code := e.launchCodeOf(u)
	if err != nil || code == "" || strings.Contains(u, e.a.token) {
		t.Fatalf("LaunchURL = %q, %v", u, err)
	}
	if status, body, _ := e.redeemCode(code); status != 200 || !strings.Contains(body, e.a.token) {
		t.Fatalf("redeem = %d %s", status, body)
	}
	bad := NewLocalClient(e.a.uiPort, strings.Repeat("0", 64))
	defer bad.Close()
	if _, err := bad.LaunchURL(t.Context()); err == nil {
		t.Fatal("LaunchURL with a wrong token must fail")
	}

	// Whatever answers on the port, the client only ever opens its own core's page.
	for _, answer := range []string{"http://evil.example/#code=" + strings.Repeat("A", 22), "/#code=short", "", "%s/#token=" + strings.Repeat("a", 64)} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			u := answer
			if strings.HasPrefix(u, "%s") {
				u = fmt.Sprintf(u, "http://"+r.Host)
			} else if strings.HasPrefix(u, "/") {
				u = "http://" + r.Host + u
			}
			writeJSON(w, 200, launchResponse{URL: u})
		}))
		cl := NewLocalClient(srv.Listener.Addr().(*net.TCPAddr).Port, "x")
		if u, err := cl.LaunchURL(t.Context()); err == nil {
			t.Errorf("LaunchURL accepted %q", u)
		}
		cl.Close()
		srv.Close()
	}
}

// showBrowser opens a launch URL; when that fails, neither the log nor stderr gets
// the token or the code (a browser or xdg-open may quote the URL in its error).
func TestShowBrowserFailureKeepsSecretsOut(t *testing.T) {
	var stderr syncBuffer
	e := newTestEnv(t, ModeBrowser, func(o *Options, s *fakeSys) {
		o.Stderr = &stderr
		s.windowErr = errors.New("no method available") // the fake quotes the URL, like xdg-open
	})
	e.a.show()
	eventually(t, "stderr message", func() bool { return strings.Contains(stderr.String(), "couldn't open the ChimeraLink window") })
	w := e.sys.snapshot().windows
	if len(w) != 1 || e.launchCodeOf(w[0]) == "" {
		t.Fatalf("windows = %v", w)
	}
	code := e.launchCodeOf(w[0])
	_ = e.a.Close()
	logData, _ := os.ReadFile(filepath.Join(e.dir, logFileName))
	for name, out := range map[string]string{"stderr": stderr.String(), "log": string(logData)} {
		if strings.Contains(out, e.a.token) || strings.Contains(out, code) {
			t.Errorf("%s carries a secret: %q", name, out)
		}
	}
	if !strings.Contains(stderr.String(), `Run "chimeralink open" to try again.`) || !strings.Contains(stderr.String(), "#code=…") {
		t.Errorf("stderr = %q", stderr.String())
	}
}

func TestRedactURLSecrets(t *testing.T) {
	tok := strings.Repeat("ab", 32)
	for in, want := range map[string]string{
		"xdg-open: no method available for opening 'http://127.0.0.1:47475/#code=AbCd-_0123456789AbCdEf'": "xdg-open: no method available for opening 'http://127.0.0.1:47475/#code=…'",
		"open http://127.0.0.1:47475/#token=" + tok + " failed":                                           "open http://127.0.0.1:47475/#token=… failed",
		"GET /api/local/events?token=" + tok + "&client=desktop":                                          "GET /api/local/events?token=…&client=desktop",
		"GET /x?a=1&token=" + tok:                     "GET /x?a=1&token=…",
		"nothing secret here, not even a barcode=123": "nothing secret here, not even a barcode=123",
	} {
		if got := redactURLSecrets(in); got != want {
			t.Errorf("redactURLSecrets(%q) = %q, want %q", in, got, want)
		}
	}
	// Every log line goes through it.
	dir := t.TempDir()
	l := newLogger(filepath.Join(dir, "x.log"), nil)
	l.printf("window: %s", "http://127.0.0.1:1/#token="+tok)
	l.close()
	if data, _ := os.ReadFile(filepath.Join(dir, "x.log")); strings.Contains(string(data), tok) || !strings.Contains(string(data), "#token=…") {
		t.Fatalf("log = %q", data)
	}
}

// The companion opens the window with a launch URL from a real core.
func TestCompanionWindowUsesLaunchURL(t *testing.T) {
	e := newTestEnv(t, ModeHeadless)
	desk := newFakeDesktop()
	c := newCompanion(CompanionOptions{Client: NewLocalClient(e.a.uiPort, e.a.token), Logf: t.Logf, sys: desk.sys()})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("the companion did not stop")
		}
	})
	eventually(t, "window", func() bool { _, _, w, _, _, _ := desk.get(); return len(w) == 1 })
	_, _, w, _, _, _ := desk.get()
	code := e.launchCodeOf(w[0])
	if code == "" || strings.Contains(w[0], e.a.token) {
		t.Fatalf("window URL = %q", w[0])
	}
	if status, body, _ := e.redeemCode(code); status != 200 || !strings.Contains(body, e.a.token) {
		t.Fatalf("redeem = %d %s", status, body)
	}
	// A "show" event opens another window with a fresh code (after the debounce).
	eventually(t, "companion stream", func() bool { return e.a.hub.desktopCount() == 1 })
	c.mu.Lock()
	c.lastOpen = time.Time{}
	c.mu.Unlock()
	e.a.show() // no UI window connected: the companion is asked
	eventually(t, "second window", func() bool { _, _, w, _, _, _ := desk.get(); return len(w) == 2 })
	_, _, w, _, _, _ = desk.get()
	if c2 := e.launchCodeOf(w[1]); c2 == "" || c2 == code {
		t.Fatalf("second window URL = %q", w[1])
	}
}

// Without a launch URL the companion opens nothing: it never falls back to the
// tokenised URL.
func TestCompanionNoTokenFallbackWhenLaunchFails(t *testing.T) {
	core := newFakeCore(t)
	core.mu.Lock()
	core.launchErr = true
	core.mu.Unlock()
	var logMu sync.Mutex
	var logs []string
	desk := newFakeDesktop()
	c := newCompanion(CompanionOptions{
		Client:     core.client(),
		Background: true,
		Logf: func(format string, args ...any) {
			logMu.Lock()
			logs = append(logs, fmt.Sprintf(format, args...))
			logMu.Unlock()
		},
		sys: desk.sys(),
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.run(ctx) }()
	defer func() { cancel(); <-done }()
	eventually(t, "connected", func() bool { return strings.Contains(desk.tray.status(), "receiving") })

	desk.tray.callbacks().OnOpen()
	eventually(t, "error notification", func() bool { n, _, _, _, _, _ := desk.get(); return len(n) == 1 })
	notes, _, windows, _, _, _ := desk.get()
	if len(windows) != 0 {
		t.Fatalf("a window was opened without a launch URL: %q", windows)
	}
	if notes[0].Body != "Couldn't open the ChimeraLink window: ChimeraLink is shutting down" {
		t.Fatalf("notification = %+v", notes[0])
	}
	c.mu.Lock()
	c.lastOpen = time.Time{} // past the debounce
	c.mu.Unlock()
	core.push("show", shellSimple{Type: "show"}) // automatic opens fail quietly
	eventually(t, "second launch attempt", func() bool { return strings.Count(strings.Join(core.recorded(), "\n"), "POST /api/local/launch") == 2 })
	time.Sleep(100 * time.Millisecond)
	if n, _, w, _, _, _ := desk.get(); len(w) != 0 || len(n) != 1 {
		t.Fatalf("windows %q, notifications %+v", w, n)
	}
	logMu.Lock()
	defer logMu.Unlock()
	for _, l := range logs {
		if strings.Contains(l, core.token) {
			t.Fatalf("log line carries the token: %q", l)
		}
	}
}

// A connection that another local user opened gets 403 on every
// route; own or unknown connections get the usual checks.
func TestForeignUserConnectionsRejected(t *testing.T) {
	e := newTestEnv(t, ModeHeadless)
	// One connection per request: the owner is looked up once per connection.
	e.hc = &http.Client{Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}, Timeout: 10 * time.Second}
	own := os.Getuid()
	code := e.a.launch.issue()

	e.sys.setPeerUID(own+1, true)
	for _, tc := range []struct {
		method, path string
		body         any
		opts         []func(*http.Request)
	}{
		{"GET", "/", nil, []func(*http.Request){noToken}},
		{"GET", "/favicon.png", nil, []func(*http.Request){noToken}},
		{"GET", "/api/local/ping", nil, nil},
		{"GET", "/api/local/state", nil, nil},
		{"GET", "/api/local/events?token=" + e.a.token, nil, []func(*http.Request){noToken}},
		{"POST", "/api/local/launch", nil, nil},
		{"POST", "/api/local/redeem", map[string]string{"code": code}, []func(*http.Request){noToken}},
		{"GET", "/api/local/nope", nil, []func(*http.Request){noToken}},
	} {
		status, body, _ := e.request(tc.method, tc.path, tc.body, tc.opts...)
		var er struct{ Error string }
		if status != 403 || json.Unmarshal(body, &er) != nil || er.Error != foreignUserMessage {
			t.Errorf("another user: %s %s = %d %s, want 403", tc.method, tc.path, status, body)
		}
	}
	logData, _ := os.ReadFile(filepath.Join(e.dir, logFileName))
	if n := strings.Count(string(logData), "refused a connection from another user"); n != 1 {
		t.Errorf("logged %d refusals, want 1 (rate limited):\n%s", n, logData)
	}

	for _, tc := range []struct {
		name  string
		uid   int
		known bool
	}{{"own user", own, true}, {"unknown user", own + 1, false}} {
		e.sys.setPeerUID(tc.uid, tc.known)
		if status, body, _ := e.request("GET", "/", nil, noToken); status != 200 || !strings.Contains(strings.ToLower(string(body)), "<html") {
			t.Errorf("%s: GET / = %d", tc.name, status)
		}
		e.call("GET", "/api/local/ping", nil, 200, nil)
		if status, _, _ := e.request("GET", "/api/local/ping", nil, noToken); status != 401 {
			t.Errorf("%s: the token is still required, got %d", tc.name, status)
		}
		// The code refused above was not used up.
		if status, body, _ := e.redeemCode(code); status != 200 || !strings.Contains(body, e.a.token) {
			t.Errorf("%s: redeem = %d %s", tc.name, status, body)
		}
		code = e.a.launch.issue()
	}

	// The lookup gets the UI server's side of each connection.
	e.sys.mu.Lock()
	local, remote := slices.Clone(e.sys.peerLookups[0]), slices.Clone(e.sys.peerLookups[1])
	e.sys.mu.Unlock()
	want := "127.0.0.1:" + strconv.Itoa(e.a.uiPort)
	if len(local) < 10 || slices.ContainsFunc(local, func(s string) bool { return s != want }) {
		t.Fatalf("lookups with local addresses %v, want %s", local, want)
	}
	if slices.ContainsFunc(remote, func(s string) bool { return !strings.HasPrefix(s, "127.0.0.1:") || s == want }) {
		t.Fatalf("remote addresses %v", remote)
	}
}

// With the real platform lookup, this process's own connections are never refused.
// Set CHIMERALINK_REQUIRE_PEER_UID=1 (Linux, with platform.LoopbackPeerUID implemented)
// to also require that the lookup knows our own connections.
func TestOwnConnectionsPassRealPeerLookup(t *testing.T) {
	type result struct {
		uid int
		ok  bool
	}
	var mu sync.Mutex
	var results []result
	e := newTestEnv(t, ModeHeadless, func(_ *Options, s *fakeSys) {
		s.peerLookup = func(local, remote net.Addr) (int, bool) {
			uid, ok := platform.LoopbackPeerUID(local, remote)
			mu.Lock()
			results = append(results, result{uid, ok})
			mu.Unlock()
			return uid, ok
		}
	})
	e.hc = &http.Client{Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}, Timeout: 10 * time.Second}
	for range 3 {
		e.call("GET", "/api/local/ping", nil, 200, nil)
		if status, _, _ := e.request("GET", "/", nil, noToken); status != 200 {
			t.Fatalf("GET / = %d", status)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(results) != 6 {
		t.Fatalf("%d lookups, want one per connection (6)", len(results))
	}
	for _, r := range results {
		if r.ok && r.uid != os.Getuid() {
			t.Fatalf("our own connection was attributed to uid %d (we are %d)", r.uid, os.Getuid())
		}
		if !r.ok && os.Getenv("CHIMERALINK_REQUIRE_PEER_UID") != "" {
			t.Fatal("platform.LoopbackPeerUID doesn't know the owner of our own connection")
		}
	}
	t.Logf("%s: platform.LoopbackPeerUID known=%v for our own connections", runtime.GOOS, results[0].ok)
}
