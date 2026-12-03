package app

import (
	"bufio"
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"chimeralink/internal/config"
	"chimeralink/internal/discovery"
	"chimeralink/internal/platform"
	"chimeralink/internal/protocol"
	"chimeralink/internal/transfer"
)

// The local API's server and client side, notifications, own and trusted device names,
// the first-run relaunch.

// serveDirect runs one request through the UI server's handler without a socket, as
// if it came from remote (the token is set).
func (e *testEnv) serveDirect(method, path, remote string) *httptest.ResponseRecorder {
	e.t.Helper()
	req := httptest.NewRequest(method, e.base+path, strings.NewReader("{}"))
	req.RemoteAddr = remote
	req.Header.Set(tokenHeader, e.a.token)
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.a.uiSrv.Handler.ServeHTTP(rec, req)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		e.t.Fatalf("%s %s from %s did not return", method, path, remote)
	}
	return rec
}

// noKeepAlive gives e's client a new connection per request (the owner of a
// connection is looked up once per connection).
func (e *testEnv) noKeepAlive() {
	e.hc = &http.Client{Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}, Timeout: 10 * time.Second}
}

func (e *testEnv) logText() string {
	e.t.Helper()
	data, _ := os.ReadFile(filepath.Join(e.dir, logFileName))
	return string(data)
}

// rawRequest sends one request with the token (plus header) on a new keep-alive
// connection and returns the answer; closes reports whether the server closes the
// connection after it (Connection: close, which Go's client turns into resp.Close).
func (e *testEnv) rawRequest(method, path, body string, header map[string]string) (status int, data []byte, closes bool) {
	e.t.Helper()
	c, err := net.DialTimeout("tcp4", strings.TrimPrefix(e.base, "http://"), 5*time.Second)
	if err != nil {
		e.t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	req, err := http.NewRequest(method, e.base+path, strings.NewReader(body))
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set(tokenHeader, e.a.token)
	for k, v := range header {
		req.Header.Set(k, v)
	}
	if err := req.Write(c); err != nil {
		e.t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(c), req)
	if err != nil {
		e.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	data, _ = io.ReadAll(resp.Body)
	return resp.StatusCode, data, resp.Close
}

// A connection whose remote address isn't a loopback address is
// refused on every route, whatever the token: on Linux any local program can connect
// to 127.0.0.1 from a socket bound to a network address, and the owner of such a
// socket may not be found.
func TestNonLoopbackConnectionsRefusedOnEveryRoute(t *testing.T) {
	e := newTestEnv(t, ModeHeadless)
	routes := localRoutes(e.a)
	for _, remote := range []string{
		"192.168.1.66:40000", "172.17.0.3:50000", "[::ffff:172.17.0.3]:50000", "[2001:db8::1]:443", "[fe80::1%en0]:1",
		"0.0.0.0:1", "10.0.0.1", "garbage", "",
	} {
		for _, r := range routes {
			rec := e.serveDirect(r[0], r[1], remote)
			var er struct{ Error string }
			if rec.Code != 403 || json.Unmarshal(rec.Body.Bytes(), &er) != nil || er.Error != notLoopbackMessage || rec.Header().Get("Connection") != "close" {
				t.Errorf("%s %s from %q = %d %s", r[0], r[1], remote, rec.Code, rec.Body)
			}
		}
	}
	select {
	case <-e.a.Done():
		t.Fatal("POST /api/local/quit got through")
	default:
	}
	e.mgr.mu.Lock()
	calls := len(e.mgr.sentTexts) + len(e.mgr.sentPaths) + len(e.mgr.declined) + len(e.mgr.cancelled) + e.mgr.cleared
	e.mgr.mu.Unlock()
	if calls != 0 {
		t.Fatalf("%d refused requests reached the transfer manager", calls)
	}
	// Loopback addresses, mapped or not, get the usual checks.
	for _, remote := range []string{"127.0.0.1:40000", "127.0.0.2:40000", "127.255.255.254:9", "[::ffff:127.0.0.1]:40000", "[::1]:40000"} {
		if rec := e.serveDirect("GET", "/api/local/ping", remote); rec.Code != 200 {
			t.Errorf("ping from %s = %d %s", remote, rec.Code, rec.Body)
		}
	}
	if n := strings.Count(e.logText(), "isn't a loopback address"); n != 1 {
		t.Errorf("logged %d refusals, want 1 (once a minute):\n%s", n, e.logText())
	}
}

// The owner of a connection is looked up on that connection's
// goroutine, never in http.Server's accept loop: a slow lookup (a huge socket table
// on Linux) delays only its own connection.
func TestPeerLookupDoesNotDelayOtherConnections(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var first atomic.Bool
	e := newTestEnv(t, ModeHeadless, func(_ *Options, s *fakeSys) {
		s.peerLookup = func(local, remote net.Addr) (int, bool) {
			if first.CompareAndSwap(false, true) {
				close(entered)
				<-release
			}
			return os.Getuid(), true
		}
	})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	t.Cleanup(unblock)

	host := strings.TrimPrefix(e.base, "http://")
	slow, err := net.Dial("tcp4", host)
	if err != nil {
		t.Fatal(err)
	}
	defer slow.Close()
	fmt.Fprintf(slow, "GET /api/local/ping HTTP/1.1\r\nHost: %s\r\n%s: %s\r\n\r\n", host, tokenHeader, e.a.token)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the owner lookup never ran")
	}

	// While that lookup hangs, other connections are accepted and served.
	hc := &http.Client{Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}, Timeout: 3 * time.Second}
	for range 3 {
		start := time.Now()
		req, _ := http.NewRequest("GET", e.base+"/api/local/ping", nil)
		req.Header.Set(tokenHeader, e.a.token)
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatalf("another connection waited for the first one's owner lookup: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode != 200 || time.Since(start) > 2*time.Second {
			t.Fatalf("ping = %d after %v", resp.StatusCode, time.Since(start))
		}
	}

	unblock()
	_ = slow.SetReadDeadline(time.Now().Add(5 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(slow), nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("the slow connection's ping = %d", resp.StatusCode)
	}
}

// Where the owner of a connection can normally be found, a redeem whose owner is
// unknown is refused (the code may come from a browser's command line), and the code
// is not used up. The same goes for every other call, the token notwithstanding.
func TestRedeemFailsClosedWhenOwnerUnknown(t *testing.T) {
	e := newTestEnv(t, ModeHeadless)
	e.noKeepAlive()
	e.sys.mu.Lock()
	e.sys.peerUIDWorks = true
	e.sys.mu.Unlock()
	code := e.a.launch.issue()
	for range 2 {
		status, body, _ := e.redeemCode(code)
		var er struct{ Error string }
		if status != 403 || json.Unmarshal([]byte(body), &er) != nil || er.Error != "This ChimeraLink couldn't check who is connecting." ||
			strings.Contains(body, e.a.token) {
			t.Fatalf("redeem with an unknown owner = %d %s", status, body)
		}
	}
	// With the token: refused all the same, and the connection is closed.
	if status, body, closes := e.rawRequest("GET", "/api/local/ping", "", nil); status != 403 ||
		!strings.Contains(string(body), unknownPeerMessage) || !closes {
		t.Fatalf("ping with the token and an unknown owner = %d %s (closes the connection: %v)", status, body, closes)
	}
	if n := strings.Count(e.logText(), "couldn't tell which user opened the connection"); n != 1 {
		t.Errorf("logged %d refusals, want 1:\n%s", n, e.logText())
	}

	e.sys.setPeerUID(os.Getuid(), true) // our own connection
	if status, body, _ := e.redeemCode(code); status != 200 || !strings.Contains(body, e.a.token) {
		t.Fatalf("redeem by our own user = %d %s (the refused attempts must not use the code up)", status, body)
	}
	// Where owners can't be found (other OSes), an unknown owner gets the usual rules.
	e.sys.mu.Lock()
	e.sys.peerUIDWorks = false
	e.sys.mu.Unlock()
	e.sys.setPeerUID(0, false)
	if status, body, _ := e.redeemCode(e.a.launch.issue()); status != 200 || !strings.Contains(body, e.a.token) {
		t.Fatalf("redeem without owner lookups = %d %s", status, body)
	}
	e.call("GET", "/api/local/ping", nil, 200, nil) // with the token
}

// localRoutes lists a request for every route of the UI server: the API's, the
// token-less ones, static files and an unknown API path.
func localRoutes(a *App) [][2]string {
	var routes [][2]string
	for pattern := range a.routes() {
		method, path, _ := strings.Cut(pattern, " ")
		routes = append(routes, [2]string{method, strings.NewReplacer("{id}", testXferID, "{index}", "0").Replace(path)})
	}
	routes = append(routes, [2]string{"GET", "/"}, [2]string{"GET", "/favicon.png"}, [2]string{"GET", "/app.js"},
		[2]string{"POST", "/api/local/redeem"}, [2]string{"GET", "/api/local/proof?nonce=" + strings.Repeat("ab", 16)},
		[2]string{"GET", "/api/local/nope"})
	slices.SortFunc(routes, func(a, b [2]string) int { return strings.Compare(a[1]+a[0], b[1]+b[0]) })
	return routes
}

// Where the owner of a connection can normally be found (Linux),
// a connection whose owner is unknown gets 403 on every route, the token and a
// launch code notwithstanding: that is what another account sees when it writes a
// request with a leaked token and closes its socket at once (orphaned request), and
// such a request must not run. The refusal closes the connection and is logged once
// a minute; our own connections and systems without owner lookups keep the usual
// rules.
func TestUnknownOwnerRefusedOnEveryRoute(t *testing.T) {
	e := newTestEnv(t, ModeHeadless)
	e.noKeepAlive()
	e.sys.mu.Lock()
	e.sys.peerUIDWorks = true
	e.sys.mu.Unlock()
	before := e.a.store.Get()
	code := e.a.launch.issue()
	for _, r := range localRoutes(e.a) {
		body := `{"device_name":"orphan","receive_mode":"off","paths":["/etc/hostname"],"peer_id":"` + testPeerID + `"}`
		if r[1] == "/api/local/redeem" {
			body = `{"code":"` + code + `"}`
		}
		status, data, closes := e.rawRequest(r[0], r[1], body, map[string]string{"Origin": e.base, "Content-Type": "application/json"})
		var er struct{ Error string }
		if status != 403 || json.Unmarshal(data, &er) != nil || er.Error != unknownPeerMessage || !closes ||
			strings.Contains(string(data), e.a.token) {
			t.Errorf("%s %s with an unknown owner = %d %s (closes the connection: %v)", r[0], r[1], status, data, closes)
		}
	}
	// Also without a lookup at all (a request that didn't come through the UI
	// server's connection context): unknown is unknown.
	if rec := e.serveDirect("GET", "/api/local/ping", "127.0.0.1:40000"); rec.Code != 403 || !strings.Contains(rec.Body.String(), unknownPeerMessage) {
		t.Errorf("ping without an owner lookup = %d %s", rec.Code, rec.Body)
	}
	select {
	case <-e.a.Done():
		t.Fatal("POST /api/local/quit got through")
	default:
	}
	e.mgr.mu.Lock()
	calls := len(e.mgr.sentTexts) + len(e.mgr.sentPaths) + len(e.mgr.declined) + len(e.mgr.cancelled) + len(e.mgr.accepted) +
		len(e.mgr.browserSends) + e.mgr.cleared
	e.mgr.mu.Unlock()
	if calls != 0 {
		t.Fatalf("%d refused requests reached the transfer manager", calls)
	}
	if after := e.a.store.Get(); after.DeviceName != before.DeviceName || after.ReceiveMode != before.ReceiveMode {
		t.Fatalf("refused requests changed the settings: %+v", after)
	}
	if st := e.a.currentStaged(); st != nil {
		t.Fatalf("refused requests staged %+v", st)
	}
	if n := strings.Count(e.logText(), "couldn't tell which user opened the connection"); n != 1 {
		t.Errorf("logged %d refusals, want 1 (once a minute):\n%s", n, e.logText())
	}

	// Our own connection: the usual rules (and keep-alive), and the code refused above
	// still works.
	e.sys.setPeerUID(os.Getuid(), true)
	if status, body, closes := e.rawRequest("GET", "/api/local/ping", "", nil); status != 200 || closes {
		t.Errorf("ping from our own user = %d %s (closes the connection: %v)", status, body, closes)
	}
	if status, _, _ := e.request("GET", "/api/local/ping", nil, noToken); status != 401 {
		t.Errorf("ping without the token from our own user = %d, want 401", status)
	}
	if status, body, _ := e.redeemCode(code); status != 200 || !strings.Contains(body, e.a.token) {
		t.Fatalf("redeem by our own user = %d %s", status, body)
	}
	// Where owners can't be found, an unknown owner gets the usual rules.
	e.sys.mu.Lock()
	e.sys.peerUIDWorks = false
	e.sys.mu.Unlock()
	e.sys.setPeerUID(0, false)
	e.call("GET", "/api/local/ping", nil, 200, nil)
	if status, _, _ := e.request("GET", "/api/local/ping", nil, noToken); status != 401 {
		t.Errorf("ping without the token = %d, want 401", status)
	}
}

// GET /api/local/proof proves that the server knows the UI
// token, without the token.
func TestProofEndpoint(t *testing.T) {
	e := newTestEnv(t, ModeHeadless)
	e.noKeepAlive()
	port := strconv.Itoa(e.a.uiPort)
	hmacHex := func(key, msg string) string {
		mac := hmac.New(sha256.New, []byte(key))
		mac.Write([]byte(msg))
		return hex.EncodeToString(mac.Sum(nil))
	}
	get := func(query string, opts ...func(*http.Request)) (int, string, http.Header) {
		t.Helper()
		status, body, h := e.request("GET", "/api/local/proof"+query, nil, append([]func(*http.Request){noToken}, opts...)...)
		return status, string(body), h
	}
	for _, nonce := range []string{strings.Repeat("0", 16), "0123456789abcdef0123456789abcdef", strings.Repeat("f", 64)} {
		for name, opts := range map[string][]func(*http.Request){
			"no token":    nil,
			"wrong token": {withHeader(tokenHeader, strings.Repeat("0", 64))},
			"own origin":  {withHeader("Origin", "http://127.0.0.1:"+port)},
			"localhost":   {withHost("localhost:" + port), withHeader("Origin", "http://localhost:"+port)},
		} {
			status, body, h := get("?nonce="+nonce, opts...)
			var pr struct{ Proof string }
			if status != 200 || json.Unmarshal([]byte(body), &pr) != nil || h.Get("Cache-Control") != "no-store" ||
				pr.Proof != hmacHex(e.a.token, "chimeralink-proof-v1\n"+port+"\n"+nonce) || strings.Contains(body, e.a.token) {
				t.Fatalf("%s: proof for %s = %d %s %v", name, nonce, status, body, h)
			}
			if pr.Proof == hmacHex(e.a.token, "chimeralink-proof-v1\n"+strconv.Itoa(e.a.uiPort+1)+"\n"+nonce) {
				t.Fatal("the proof doesn't depend on the port")
			}
		}
	}
	for _, query := range []string{
		"", "?nonce=", "?x=" + strings.Repeat("0", 16), "?nonce=" + strings.Repeat("0", 15), "?nonce=" + strings.Repeat("0", 65),
		"?nonce=" + strings.Repeat("A", 16), "?nonce=" + strings.Repeat("g", 16), "?nonce=%20" + strings.Repeat("0", 16),
		"?nonce=" + strings.Repeat("0", 16) + "&nonce=" + strings.Repeat("1", 16),
	} {
		if status, body, _ := get(query); status != 400 || strings.Contains(body, "proof") {
			t.Errorf("GET /api/local/proof%s = %d %s, want 400", query, status, body)
		}
	}
	nonce := "?nonce=" + strings.Repeat("ab", 16)
	for name, opt := range map[string]func(*http.Request){
		"foreign origin": withHeader("Origin", "http://evil.example"),
		"null origin":    withHeader("Origin", "null"),
		"other port":     withHeader("Origin", "http://127.0.0.1:1"),
		"foreign host":   withHost("evil.example:" + port),
	} {
		if status, body, _ := get(nonce, opt); status != 403 || strings.Contains(body, "proof") {
			t.Errorf("%s: proof = %d %s, want 403", name, status, body)
		}
	}
	if rec := e.serveDirect("GET", "/api/local/proof"+nonce, "172.17.0.3:5000"); rec.Code != 403 {
		t.Errorf("proof from a non-loopback address = %d", rec.Code)
	}
	e.sys.setPeerUID(os.Getuid()+1, true)
	if status, body, _ := get(nonce); status != 403 || !strings.Contains(body, foreignUserMessage) {
		t.Errorf("proof for another user = %d %s", status, body)
	}
	e.sys.setPeerUID(0, false)
	// It opens nothing else: other methods still need the token.
	if status, _, _ := e.request("POST", "/api/local/proof"+nonce, nil, noToken); status != 401 {
		t.Errorf("POST proof = %d, want 401", status)
	}
}

// ---- the client side ----

// recordingServer stands in for whatever answers on the port that a runtime.json
// names: it records every connection, every byte it receives and every request.
type recordingServer struct {
	*httptest.Server
	mu    sync.Mutex
	conns int
	got   bytes.Buffer
	reqs  []string
}

func newRecordingServer(t *testing.T) *recordingServer {
	t.Helper()
	rs := &recordingServer{}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rs.mu.Lock()
		rs.reqs = append(rs.reqs, r.Method+" "+r.URL.Path+" token="+r.Header.Get(tokenHeader))
		rs.mu.Unlock()
		switch r.URL.Path {
		case "/api/local/launch":
			writeJSON(w, 200, launchResponse{URL: "http://" + r.Host + "/#code=" + strings.Repeat("A", 22)})
		default:
			writeJSON(w, 200, PingResponse{OK: true, PID: 4242, Version: "not a core"})
		}
	}))
	srv.Listener = &recordingListener{Listener: srv.Listener, rs: rs}
	srv.Start()
	t.Cleanup(srv.Close)
	rs.Server = srv
	return rs
}

func (rs *recordingServer) port() int { return rs.Listener.Addr().(*net.TCPAddr).Port }

func (rs *recordingServer) snapshot() (conns int, got string, reqs []string) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.conns, rs.got.String(), slices.Clone(rs.reqs)
}

type recordingListener struct {
	net.Listener
	rs *recordingServer
}

func (l *recordingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.rs.mu.Lock()
	l.rs.conns++
	l.rs.mu.Unlock()
	return &recordingConn{Conn: c, rs: l.rs}, nil
}

type recordingConn struct {
	net.Conn
	rs *recordingServer
}

func (c *recordingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.rs.mu.Lock()
	c.rs.got.Write(p[:n])
	c.rs.mu.Unlock()
	return n, err
}

// writeRuntimeFile writes a runtime.json naming port and token.
func writeRuntimeFile(t *testing.T, dir string, port int, token string) {
	t.Helper()
	data, _ := json.Marshal(RuntimeInfo{PID: 4242, UIPort: port, Token: token, Version: "9.9.9", StartedAt: time.Now()})
	if err := os.WriteFile(filepath.Join(dir, runtimeFileName), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// Without the core lock, FindRunning contacts nothing. A program
// that took the port of a crashed core and answers its ping is never asked (so it
// gets no token), and a restarting `serve` doesn't take it for a running ChimeraLink.
func TestFindRunningNeedsTheCoreLock(t *testing.T) {
	dir := t.TempDir()
	rs := newRecordingServer(t)
	token := strings.Repeat("ab", 32)
	writeRuntimeFile(t, dir, rs.port(), token)
	for range 3 {
		if c, _, err := FindRunning(t.Context(), dir); !errors.Is(err, ErrNotRunning) {
			c.Close()
			t.Fatalf("FindRunning without the core lock: %v", err)
		}
	}
	time.Sleep(50 * time.Millisecond)
	if conns, got, reqs := rs.snapshot(); conns != 0 || got != "" || len(reqs) != 0 {
		t.Fatalf("the port was contacted: %d connections, %q, %v", conns, got, reqs)
	}

	lock, err := TryLockFile(coreLockPath(dir)) // a core holds the lock
	if err != nil {
		t.Fatal(err)
	}
	c, info, err := FindRunning(t.Context(), dir)
	if err != nil {
		t.Fatalf("FindRunning with the core lock held: %v", err)
	}
	c.Close()
	if _, _, reqs := rs.snapshot(); info.PID != 4242 || !slices.Equal(reqs, []string{"GET /api/local/ping token=" + token}) {
		t.Fatalf("pid %d, requests %v", info.PID, reqs)
	}
	lock.Release()
	if _, _, err := FindRunning(t.Context(), dir); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("after the core lock was released: %v", err)
	}
	if _, _, reqs := rs.snapshot(); len(reqs) != 1 {
		t.Fatalf("requests %v", reqs)
	}
}

// A core that crashed left runtime.json behind and another
// program took its UI port and answers pings. A restarting core (what `serve` checks
// first, then starts) doesn't take that program for a running ChimeraLink: it starts, on
// another port, and from then on FindRunning finds it. The program never hears from it.
func TestRestartingCoreIgnoresPortSquatter(t *testing.T) {
	rs := newRecordingServer(t)
	var dir string
	e := newTestEnv(t, ModeHeadless, func(o *Options, _ *fakeSys) {
		dir = o.ConfigDir
		o.UIPort = rs.port() // the old port, now taken
		writeRuntimeFile(t, dir, rs.port(), strings.Repeat("ef", 32))
		if c, _, err := FindRunning(t.Context(), dir); !errors.Is(err, ErrNotRunning) {
			c.Close()
			t.Fatalf("FindRunning before the restart: %v", err)
		}
	})
	if e.a.uiPort == rs.port() {
		t.Fatal("the core got the taken port")
	}
	c, info, err := FindRunning(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if info.UIPort != e.a.uiPort || info.PID != os.Getpid() {
		t.Fatalf("found %+v, want the restarted core on port %d", info, e.a.uiPort)
	}
	if conns, got, reqs := rs.snapshot(); conns != 0 || got != "" || len(reqs) != 0 {
		t.Fatalf("the program on the old port was contacted: %d connections, %q %v", conns, got, reqs)
	}
}

// A LocalClient checks who owns the listener it connected to
// before it sends anything: another user's program gets no request and no token.
func TestLocalClientRefusesAnotherUsersListener(t *testing.T) {
	dir := t.TempDir()
	rs := newRecordingServer(t)
	token := strings.Repeat("cd", 32)
	writeRuntimeFile(t, dir, rs.port(), token)
	lock, err := TryLockFile(coreLockPath(dir)) // e.g. a core that is starting
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()

	var mu sync.Mutex
	var lookups [][2]string
	owner := func(uid int, known bool) listenerCheck {
		return listenerCheck{owner: func(local, remote net.Addr) (int, bool) {
			mu.Lock()
			lookups = append(lookups, [2]string{local.String(), remote.String()})
			mu.Unlock()
			return uid, known
		}}
	}
	other := os.Getuid() + 1
	if c, _, err := findRunning(t.Context(), dir, owner(other, true)); !errors.Is(err, ErrNotRunning) {
		c.Close()
		t.Fatalf("FindRunning with another user's listener: %v", err)
	}
	c := newLocalClient(rs.port(), token, owner(other, true))
	if _, err := c.Ping(t.Context()); !errors.Is(err, ErrForeignListener) {
		t.Fatalf("Ping: %v", err)
	}
	if _, err := c.LaunchURL(t.Context()); !errors.Is(err, ErrForeignListener) {
		t.Fatalf("LaunchURL: %v", err)
	}
	err = c.Events(t.Context(), func(string, []byte) error { return nil })
	if !errors.Is(err, ErrForeignListener) {
		t.Fatalf("Events: %v", err)
	}
	c.Close()
	time.Sleep(50 * time.Millisecond)
	if _, got, reqs := rs.snapshot(); got != "" || len(reqs) != 0 {
		t.Fatalf("another user's listener received %q %v", got, reqs)
	}
	mu.Lock()
	seen := slices.Clone(lookups)
	mu.Unlock()
	// The lookup gets the client's side of the connection: its own address first.
	server := rs.Listener.Addr().String()
	if len(seen) < 4 || slices.ContainsFunc(seen, func(l [2]string) bool {
		return l[1] != server || !strings.HasPrefix(l[0], "127.0.0.1:") || l[0] == server
	}) {
		t.Fatalf("lookups %v, server %s", seen, server)
	}

	// Our own user's listener, or one whose owner can't be found, is used.
	for _, check := range []listenerCheck{owner(os.Getuid(), true), owner(0, false)} {
		c, _, err := findRunning(t.Context(), dir, check)
		if err != nil {
			t.Fatal(err)
		}
		c.Close()
	}
	if _, _, reqs := rs.snapshot(); !slices.Equal(reqs, []string{"GET /api/local/ping token=" + token, "GET /api/local/ping token=" + token}) {
		t.Fatalf("requests %v", reqs)
	}
}

// While the owner is unknown although lookups normally work (the server
// may not have accepted the connection yet), the client looks again before it sends,
// and stops looking once the owner is known.
func TestListenerOwnerLookedUpAgainWhileUnknown(t *testing.T) {
	rs := newRecordingServer(t)
	var calls atomic.Int32
	thenOwner := func(uid int) listenerCheck {
		return listenerCheck{
			owner: func(local, remote net.Addr) (int, bool) {
				if calls.Add(1) < 3 {
					return 0, false
				}
				return uid, true
			},
			works: func() bool { return true },
		}
	}
	c := newLocalClient(rs.port(), "token", thenOwner(os.Getuid()))
	if _, err := c.Ping(t.Context()); err != nil || calls.Load() != 3 {
		t.Fatalf("Ping: %v after %d lookups", err, calls.Load())
	}
	c.Close()

	// Another user's listener once its owner is known (looked up until the retries end).
	calls.Store(0)
	c = newLocalClient(rs.port(), "token", thenOwner(os.Getuid()+1))
	if _, err := c.Ping(t.Context()); !errors.Is(err, ErrForeignListener) || calls.Load() != int32(1+len(ownerRetryDelays)) {
		t.Fatalf("Ping: %v after %d lookups", err, calls.Load())
	}
	c.Close()

	calls.Store(0)
	c = newLocalClient(rs.port(), "token", listenerCheck{
		owner: func(local, remote net.Addr) (int, bool) { calls.Add(1); return 0, false },
		works: func() bool { return false },
	})
	defer c.Close()
	if _, err := c.Ping(t.Context()); err != nil || calls.Load() != 1 {
		t.Fatalf("Ping without working lookups: %v after %d lookups", err, calls.Load())
	}
	// The two pings that were let through arrived; the refused one sent nothing.
	if _, got, _ := rs.snapshot(); strings.Count(got, "GET /api/local/ping") != 2 {
		t.Fatalf("received %q", got)
	}
}

// Around the moment the server accepts the connection, a lookup can name root as the
// owner of the server's end (the kernel reads the uid before the accept and the inode
// after it). The client looks again while the owner is another user's and uses the
// connection once it turns out to be ours; a listener that stays another user's is
// refused even when its owner can't be found any more.
func TestListenerOwnerLookedUpAgainWhileAnotherUsers(t *testing.T) {
	rs := newRecordingServer(t)
	me := os.Getuid()
	type answer struct {
		uid   int
		known bool
	}
	ours, other := answer{me, true}, answer{me + 1, true}
	root := answer{0, true}
	if me == 0 {
		root = other // when the tests run as root, uid 0 is ours
	}
	for _, tt := range []struct {
		name    string
		answers []answer // the last one repeats
		refused bool
		lookups int
	}{
		{"accepted during the first lookup", []answer{root, ours}, false, 2},
		{"accepted during the third lookup", []answer{root, root, root, ours}, false, 4},
		{"another user's", []answer{other}, true, 1 + len(ownerRetryDelays)},
		{"another user's, then gone", []answer{other, {0, false}}, true, 1 + len(ownerRetryDelays)},
	} {
		var calls atomic.Int32
		c := newLocalClient(rs.port(), "token", listenerCheck{
			owner: func(local, remote net.Addr) (int, bool) {
				a := tt.answers[min(int(calls.Add(1))-1, len(tt.answers)-1)]
				return a.uid, a.known
			},
			works: func() bool { return true },
		})
		_, err := c.Ping(t.Context())
		c.Close()
		if errors.Is(err, ErrForeignListener) != tt.refused || (!tt.refused && err != nil) || int(calls.Load()) != tt.lookups {
			t.Errorf("%s: Ping: %v after %d lookups; want refused %v after %d", tt.name, err, calls.Load(), tt.refused, tt.lookups)
		}
	}
	if _, got, reqs := rs.snapshot(); len(reqs) != 2 || strings.Count(got, "GET /api/local/ping") != 2 {
		t.Fatalf("the listener received %q %v; want the two pings that were let through", got, reqs)
	}
}

// ---- names ----

// This device never takes a name that looks like a device ID or a short ID.
func TestIDLikeOwnNamesRejected(t *testing.T) {
	e := newTestEnv(t, ModeBrowser)
	for _, name := range []string{"6178-89A9", "617889a9", " 6178-89a9 ", "DEADBEEF", strings.Repeat("ab", 32), testPeerID, "6178-89A9\u200e"} {
		for _, path := range []string{"PATCH /api/local/settings", "POST /api/local/first-run"} {
			method, p, _ := strings.Cut(path, " ")
			status, body, _ := e.request(method, p, map[string]any{"device_name": name})
			var er struct{ Error string }
			if status != 400 || json.Unmarshal(body, &er) != nil || er.Error != "Pick a name that doesn't look like a device ID." {
				t.Errorf("%s %q = %d %s", path, name, status, body)
			}
		}
	}
	if s := e.a.store.Get(); s.DeviceName != "Test Mac" || s.FirstRunDone {
		t.Fatalf("settings changed: %+v", s)
	}
	for _, name := range []string{"Desk 6178-89A9", "cafe", "beef1", "Studio Mac"} {
		var v SettingsView
		e.call("PATCH", "/api/local/settings", map[string]any{"device_name": name}, 200, &v)
		if v.DeviceName != name {
			t.Fatalf("name = %q, want %q", v.DeviceName, name)
		}
	}
	// A current name like that (an OS host name such as a container's "87096016ef04")
	// doesn't keep other settings from changing.
	if _, err := e.a.store.Update(func(s *config.Settings) { s.DeviceName = "87096016ef04" }); err != nil {
		t.Fatal(err)
	}
	e.call("PATCH", "/api/local/settings", map[string]any{"receive_mode": "trusted"}, 200, nil)
	var resp firstRunResponse
	e.call("POST", "/api/local/first-run", map[string]any{"device_name": "", "launch_at_login": false}, 200, &resp)

	// `chimeralink config set device_name` without a running core, and `serve --name`.
	dir := t.TempDir()
	idLike, fine := "6178-89A9", "Laptop"
	if _, err := SaveSettings(dir, SettingsPatch{DeviceName: &idLike}); err == nil || err.Error() != idLikeNameMessage {
		t.Fatalf("SaveSettings: %v", err)
	}
	if v, err := SaveSettings(dir, SettingsPatch{DeviceName: &fine}); err != nil || v.DeviceName != fine {
		t.Fatalf("SaveSettings: %+v %v", v, err)
	}
	opts := Options{ConfigDir: t.TempDir(), Mode: ModeHeadless, Name: idLike, Stdout: io.Discard, Stderr: io.Discard, sys: newFakeSys().funcs()}
	if a, err := newBase(opts); err == nil {
		_ = a.Close()
		t.Fatal("serve --name with a device ID started")
	} else if err.Error() != "invalid setting: "+idLikeNameMessage {
		t.Fatalf("serve --name: %v", err)
	}
}

// When discovery shows a trusted device under a new name (from its signed
// announcement or its TLS-verified info), the stored name follows, so the name people
// see and pick it by stays reserved for it while it is away.
func TestTrustedDeviceNameFollowsRename(t *testing.T) {
	e := newTestEnv(t, ModeHeadless)
	e.disc.setPeers(testPeer("192.168.1.40:47474"))
	e.call("POST", "/api/local/devices/"+testPeerID+"/trust", map[string]bool{"trusted": true}, 200, nil)
	events := e.openEvents(t.Context())
	events.nextNamed(t, "hello")

	renamed := testPeer("192.168.1.40:47474")
	renamed.Info.Name = "Morgan's Gaming Rig"
	stranger := testPeer("192.168.1.41:47474")
	stranger.Info.ID, stranger.Info.Name = strings.Repeat("3", 64), "Gaming PC"
	e.disc.setPeers(renamed, stranger)
	e.a.markDirty(dirtyPeers) // what discovery's OnChange does
	eventually(t, "renamed", func() bool {
		s := e.a.store.Get()
		return len(s.TrustedDevices) == 1 && s.TrustedDevices[0].Name == "Morgan's Gaming Rig"
	})
	if s := e.a.store.Get(); s.TrustedDevices[0].ID != testPeerID || s.TrustedDevices[0].Platform != protocol.PlatformWindows {
		t.Fatalf("trusted = %+v", s.TrustedDevices)
	}
	saved, err := config.OpenReadOnly(e.dir, DefaultSettings())
	if err != nil || len(saved.Get().TrustedDevices) != 1 || saved.Get().TrustedDevices[0].Name != "Morgan's Gaming Rig" {
		t.Fatalf("config.json: %+v %v", saved.Get().TrustedDevices, err)
	}
	// The window hears of it.
	for i := 0; ; i++ {
		if i == 20 {
			t.Fatal("no settings event with the new name")
		}
		if d := events.nextNamed(t, "settings"); strings.Contains(d, "Morgan's Gaming Rig") {
			break
		}
	}
	// Away again: the new name stays.
	e.disc.setPeers()
	e.a.markDirty(dirtyPeers)
	time.Sleep(50 * time.Millisecond)
	if s := e.a.store.Get(); s.TrustedDevices[0].Name != "Morgan's Gaming Rig" || len(s.TrustedDevices) != 1 {
		t.Fatalf("trusted = %+v", s.TrustedDevices)
	}
}

// Discovery never evicts trusted devices from a full table (Options.Keep
// is "is this ID trusted").
func TestDiscoveryKeepsTrustedDevices(t *testing.T) {
	o := fullCoreOptions(t, filepath.Join(t.TempDir(), "chimeralink"))
	var keep func(string) bool
	o.newDiscovery = func(d discovery.Options) discoveryAPI { keep = d.Keep; return &fakeDisc{} }
	a, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if keep == nil || keep(testPeerID) {
		t.Fatal("Keep must be set and report untrusted devices as false")
	}
	if err := a.store.Trust(config.TrustedDevice{ID: testPeerID, Name: "Gaming PC"}); err != nil {
		t.Fatal(err)
	}
	if !keep(testPeerID) || !keep(strings.ToUpper(testPeerID)) || keep(strings.Repeat("3", 64)) {
		t.Fatal("Keep doesn't follow the trusted devices")
	}
	if err := a.store.Untrust(testPeerID); err != nil || keep(testPeerID) {
		t.Fatalf("after untrust: %v", err)
	}
}

// ---- notifications ----

// A received text's notification carries its length only, in the macOS shell too: the
// shell hands it to the system's notification service, which shows it as a banner,
// keeps it in Notification Center and may show it on the lock screen, and received text
// is often a password or a code. The desktop event of the same notification is the same.
func TestShellTextNotificationCarriesOnlyLength(t *testing.T) {
	const secret = "db-password: S3cr3t-Hunter2!" // 28 characters
	for _, tc := range []struct {
		copy bool
		body string
	}{{true, "28 characters – copied to the clipboard"}, {false, "28 characters"}} {
		e := newTestEnv(t, ModeShell)
		if _, err := e.a.store.Update(func(s *config.Settings) { s.CopyTextToClipboard = tc.copy }); err != nil {
			t.Fatal(err)
		}
		desk := e.openDesktopEvents(t.Context())
		desk.nextNamed(t, "hello")
		push(e.a, textDoneSnap(secret), transfer.StatePending)
		var n shellNotify
		if d, _ := desk.collect(t, "notify"); json.Unmarshal([]byte(d), &n) != nil || n.Category != "text" || n.Body != tc.body {
			t.Fatalf("notify event = %s", d)
		}
		eventually(t, "shell notify line", func() bool { return strings.Contains(e.out.String(), `"category":"text"`) })
		var line shellNotify
		for l := range strings.Lines(e.out.String()) {
			if strings.Contains(l, `"category":"text"`) {
				_ = json.Unmarshal([]byte(strings.TrimPrefix(strings.TrimSpace(l), shellPrefix)), &line)
			}
		}
		if line.Body != tc.body || line.Title != "Text from Gaming PC" || strings.Contains(e.out.String(), "S3cr3t") {
			t.Fatalf("shell line = %+v (output %q)", line, e.out.String())
		}
		if s := e.sys.snapshot(); len(s.notes) != 0 || tc.copy && s.clipboard != secret {
			t.Fatalf("shell mode: %+v", s)
		}
	}
}

// A desktop companion never passes a text's content on to the OS notification, even
// from an older core whose notify event still quotes it.
func TestCompanionTextNotificationNeverQuotesText(t *testing.T) {
	core := newFakeCore(t)
	r := startCompanion(t, core, true)
	id, unknown := strings.Repeat("0a", 16), strings.Repeat("0b", 16)
	text := transfer.Snapshot{ID: id, Direction: transfer.Incoming, Kind: protocol.KindText, State: transfer.StateDone,
		Text: "db-password: S3cr3t-Hunter2!", Items: []protocol.ItemSummary{}}
	core.push("transfer", text)
	core.push("notify", shellNotify{Type: "notify", Title: "Text from Mac", Body: text.Text + " - copied to clipboard", TransferID: id, Category: "text"})
	core.push("notify", shellNotify{Type: "notify", Title: "Text from Mac", Body: "S3cr3t without a transfer", TransferID: unknown, Category: "text"})
	core.push("notify", shellNotify{Type: "notify", Title: "Text from Mac", Body: "1 character", TransferID: unknown, Category: "text"})
	core.push("notify", shellNotify{Type: "notify", Title: "Text from Mac", Body: "28 characters – copied to the clipboard", TransferID: id, Category: "text"})
	eventually(t, "notifications", func() bool { n, _, _, _, _, _ := r.desk.get(); return len(n) == 4 })
	notes, _, _, _, _, _ := r.desk.get()
	var bodies []string
	for _, n := range notes {
		bodies = append(bodies, n.Body)
	}
	slices.Sort(bodies)
	if want := []string{"1 character", "28 characters", "28 characters – copied to the clipboard", "A text snippet"}; !slices.Equal(bodies, want) {
		t.Fatalf("bodies = %q, want %q", bodies, want)
	}
}

// ---- first-run relaunch ----

// The relaunched installed copy gets --config-dir unless this core uses the default
// config directory.
func TestRelaunchPassesNonDefaultConfigDir(t *testing.T) {
	for _, tc := range []struct {
		name       string
		defaultDir func(dir string) string
		flag       bool
	}{
		{"default", func(dir string) string { return dir }, false},
		{"default, not clean", func(dir string) string { return dir + string(filepath.Separator) + "." }, false},
		{"another one", func(dir string) string { return filepath.Join(dir, "elsewhere") }, true},
		{"unknown", func(string) string { return "" }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t, ModeBrowser, func(o *Options, s *fakeSys) {
				s.installed, s.location = false, "/home/u/.local/bin/chimeralink"
				s.selfInstall = platform.InstallResult{Relaunch: "/home/u/.local/bin/chimeralink"}
			})
			e.sys.mu.Lock()
			e.sys.configDir = tc.defaultDir(e.a.dir)
			e.sys.mu.Unlock()
			var resp firstRunResponse
			e.call("POST", "/api/local/first-run", map[string]any{"device_name": "Laptop", "launch_at_login": true, "self_install": true}, 200, &resp)
			want := []string{"--background"}
			if tc.flag {
				want = append(want, "--config-dir", e.a.dir)
			}
			if started := e.sys.snapshot().started; !resp.Relaunching || len(started) != 1 || !slices.Equal(started[0].args, want) {
				t.Fatalf("relaunching %v, started %+v, want args %q", resp.Relaunching, started, want)
			}
		})
	}
}

// Unticking "Open ChimeraLink when I log in" in a first run that self-installs
// removes the login item even when the install kept it and pointed it at the installed
// copy, where launchAtLogin (which only recognises this executable's item) can't see
// it. It works whether the install removes the item itself or not.
func TestFirstRunSelfInstallOptOutRemovesItemOfInstalledCopy(t *testing.T) {
	const downloads, installed = "/home/u/Downloads/chimeralink", "/home/u/.local/bin/chimeralink"
	setup := func(removes bool) func(*Options, *fakeSys) {
		return func(o *Options, s *fakeSys) {
			s.goos, s.exe = "linux", downloads
			s.loginItem, s.loginTarget = true, installed // from an earlier `chimeralink install --no-service`
			s.installed, s.location, s.removeOnOptOut = false, installed, removes
			s.selfInstall = platform.InstallResult{Installed: []string{"copied"}, Relaunch: installed}
		}
	}
	for _, removes := range []bool{false, true} {
		t.Run(fmt.Sprintf("install removes it: %v", removes), func(t *testing.T) {
			e := newTestEnv(t, ModeBrowser, setup(removes))
			if s := e.sys.snapshot(); !s.loginItem || e.a.store.Get().LaunchAtLogin {
				t.Fatalf("start: item %v, stored %v", s.loginItem, e.a.store.Get().LaunchAtLogin)
			}
			var resp firstRunResponse
			e.call("POST", "/api/local/first-run", map[string]any{"device_name": "Laptop", "launch_at_login": false, "self_install": true}, 200, &resp)
			s := e.sys.snapshot()
			if !resp.Relaunching || len(resp.Notes) != 0 || s.loginItem || e.a.store.Get().LaunchAtLogin ||
				len(s.installOpts) != 1 || s.installOpts[0].Autostart {
				t.Fatalf("resp %+v, item %v (-> %s), stored %v, install options %+v", resp, s.loginItem, s.loginTarget, e.a.store.Get().LaunchAtLogin, s.installOpts)
			}
		})
	}
	// Ticked: the install points the item at the installed copy, which keeps it.
	e := newTestEnv(t, ModeBrowser, setup(false))
	e.call("POST", "/api/local/first-run", map[string]any{"device_name": "Laptop", "launch_at_login": true, "self_install": true}, 200, nil)
	if s := e.sys.snapshot(); !s.loginItem || s.loginTarget != installed || len(s.loginCalls) != 0 || !e.a.store.Get().LaunchAtLogin {
		t.Fatalf("item %v -> %s, calls %v, stored %v", s.loginItem, s.loginTarget, s.loginCalls, e.a.store.Get().LaunchAtLogin)
	}
}
