//go:build linux

package app

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"chimeralink/internal/platform"
)

// TestForeignUserRealConnection checks end to end, with the real
// platform.LoopbackPeerUID, that a request from a process of another user gets 403 even
// with the right token, and our own requests pass. It needs root (to start that
// process as nobody) and CHIMERALINK_REQUIRE_PEER_UID=1, for example in Docker:
//
//	docker run --rm --user 0 -e CHIMERALINK_REQUIRE_PEER_UID=1 … ./app.test -test.run TestForeignUserRealConnection -test.v
func TestForeignUserRealConnection(t *testing.T) {
	if os.Getuid() != 0 || os.Getenv("CHIMERALINK_REQUIRE_PEER_UID") == "" {
		t.Skip("needs root and CHIMERALINK_REQUIRE_PEER_UID=1 (Docker: --user 0)")
	}
	e := newTestEnv(t, ModeHeadless, func(_ *Options, s *fakeSys) { s.peerLookup = platform.LoopbackPeerUID })
	e.call("GET", "/api/local/ping", nil, 200, nil) // our own connection

	code := e.a.launch.issue()
	for _, tc := range []struct{ method, path, body string }{
		{"GET", "/api/local/ping", ""},
		{"GET", "/", ""},
		{"POST", "/api/local/redeem", `{"code":"` + code + `"}`},
	} {
		cmd := exec.Command(os.Args[0], "-test.run=^TestHelperForeignRequest$", "-test.v")
		cmd.Env = append(os.Environ(),
			"CHIMERALINK_HELPER_METHOD="+tc.method, "CHIMERALINK_HELPER_URL="+e.base+tc.path,
			"CHIMERALINK_HELPER_BODY="+tc.body, "CHIMERALINK_HELPER_TOKEN="+e.a.token)
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 65534, Gid: 65534}}
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), "helper status 403") {
			t.Errorf("%s %s as nobody: %v\n%s", tc.method, tc.path, err, out)
			continue
		}
		for line := range strings.Lines(string(out)) {
			if strings.HasPrefix(line, "helper status") {
				t.Logf("%s %s from another user: %s", tc.method, tc.path, strings.TrimSpace(line))
			}
		}
	}
	// The code refused above is still good for us.
	if status, body, _ := e.redeemCode(code); status != 200 {
		t.Fatalf("redeem = %d %s", status, body)
	}
}

// TestHelperForeignRequest is the request half of TestForeignUserRealConnection and
// TestForeignUserNonLoopbackSource (run as a child process). CHIMERALINK_HELPER_FROM, if
// set, is the local address its socket is bound to.
func TestHelperForeignRequest(t *testing.T) {
	u := os.Getenv("CHIMERALINK_HELPER_URL")
	if u == "" {
		t.Skip("helper process only")
	}
	req, err := http.NewRequest(os.Getenv("CHIMERALINK_HELPER_METHOD"), u, strings.NewReader(os.Getenv("CHIMERALINK_HELPER_BODY")))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(tokenHeader, os.Getenv("CHIMERALINK_HELPER_TOKEN"))
	d := &net.Dialer{Timeout: 5 * time.Second}
	if from := os.Getenv("CHIMERALINK_HELPER_FROM"); from != "" {
		d.LocalAddr = &net.TCPAddr{IP: net.ParseIP(from)}
	}
	tr := &http.Transport{Proxy: nil, DialContext: d.DialContext}
	resp, err := (&http.Client{Transport: tr, Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	fmt.Printf("helper status %d (uid %d)\n", resp.StatusCode, os.Getuid())
}

// nonLoopbackIPv4 returns one of this machine's non-loopback IPv4 addresses (Docker:
// eth0), or skips the test.
func nonLoopbackIPv4(t *testing.T) net.IP {
	t.Helper()
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if ipn, ok := a.(*net.IPNet); ok && ipn.IP.To4() != nil && !ipn.IP.IsLoopback() {
			return ipn.IP
		}
	}
	t.Skip("no non-loopback IPv4 address")
	return nil
}

// TestForeignUserNonLoopbackSource: another user connects to the 127.0.0.1 UI server
// from a socket bound to one of this machine's network addresses (not a loopback
// address), which an owner lookup of loopback sockets alone would miss; the token and
// a launch code taken from a browser's command line must not get through. Needs root
// and CHIMERALINK_REQUIRE_PEER_UID=1 (Docker: --user 0).
func TestForeignUserNonLoopbackSource(t *testing.T) {
	if os.Getuid() != 0 || os.Getenv("CHIMERALINK_REQUIRE_PEER_UID") == "" {
		t.Skip("needs root and CHIMERALINK_REQUIRE_PEER_UID=1 (Docker: --user 0)")
	}
	from := nonLoopbackIPv4(t).String()
	e := newTestEnv(t, ModeHeadless, func(_ *Options, s *fakeSys) { s.peerLookup = platform.LoopbackPeerUID })
	code := e.a.launch.issue()
	for _, tc := range []struct{ method, path, body, from string }{
		{"POST", "/api/local/redeem", `{"code":"` + code + `"}`, ""},
		{"POST", "/api/local/redeem", `{"code":"` + code + `"}`, from},
		{"GET", "/api/local/state", "", from},
		{"GET", "/", "", from},
	} {
		cmd := exec.Command(os.Args[0], "-test.run=^TestHelperForeignRequest$", "-test.v")
		cmd.Env = append(os.Environ(),
			"CHIMERALINK_HELPER_METHOD="+tc.method, "CHIMERALINK_HELPER_URL="+e.base+tc.path,
			"CHIMERALINK_HELPER_BODY="+tc.body, "CHIMERALINK_HELPER_TOKEN="+e.a.token, "CHIMERALINK_HELPER_FROM="+tc.from)
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 65534, Gid: 65534}}
		out, _ := cmd.CombinedOutput()
		source := tc.from
		if source == "" {
			source = "127.0.0.1"
		}
		if !strings.Contains(string(out), "helper status 403") {
			t.Errorf("as nobody from %s: %s %s was not refused:\n%s", source, tc.method, tc.path, out)
		}
	}
	if status, body, _ := e.redeemCode(code); status != 200 {
		t.Fatalf("the code must still be good for us: %d %s", status, body)
	}
}

// TestOwnNonLoopbackSourceRefused: a connection to the UI server
// from a socket bound to a network address is refused even for our own user and with
// the token (no root needed).
func TestOwnNonLoopbackSourceRefused(t *testing.T) {
	ip := nonLoopbackIPv4(t)
	e := newTestEnv(t, ModeHeadless, func(_ *Options, s *fakeSys) { s.peerLookup = platform.LoopbackPeerUID })
	d := &net.Dialer{LocalAddr: &net.TCPAddr{IP: ip}, Timeout: 5 * time.Second}
	hc := &http.Client{Transport: &http.Transport{Proxy: nil, DialContext: d.DialContext, DisableKeepAlives: true}, Timeout: 10 * time.Second}
	code := e.a.launch.issue()
	for _, tc := range []struct{ method, path, body string }{
		{"GET", "/api/local/state", ""},
		{"GET", "/", ""},
		{"POST", "/api/local/redeem", `{"code":"` + code + `"}`},
		{"GET", "/api/local/proof?nonce=" + strings.Repeat("ab", 16), ""},
	} {
		req, _ := http.NewRequest(tc.method, e.base+tc.path, strings.NewReader(tc.body))
		req.Header.Set(tokenHeader, e.a.token)
		resp, err := hc.Do(req)
		if err != nil {
			t.Skipf("can't connect to 127.0.0.1 from %s: %v", ip, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 403 || !strings.Contains(string(body), notLoopbackMessage) {
			t.Errorf("%s %s from %s = %d %s", tc.method, tc.path, ip, resp.StatusCode, body)
		}
	}
	if status, body, _ := e.redeemCode(code); status != 200 {
		t.Fatalf("the code must still be good from 127.0.0.1: %d %s", status, body)
	}
}

// Unknown owners with the real owner lookups, no root needed: where lookups
// work, every connection of a real client is known (it holds its socket while it waits
// for the answer), so our own requests pass on new and kept-alive connections, the
// event stream, launch codes, the proof and the UI files; a request whose socket is
// closed right after it was written (orphaned) is refused although it carries the
// token, and so changes nothing.
func TestOrphanedRequestRefusedOwnRequestsPass(t *testing.T) {
	if !platform.LoopbackPeerUIDWorks() {
		t.Skip("owner lookups don't work here")
	}
	e := newTestEnv(t, ModeHeadless, func(_ *Options, s *fakeSys) {
		s.peerLookup = platform.LoopbackPeerUID
		s.peerUIDWorks = true
	})
	for range 20 {
		e.call("GET", "/api/local/ping", nil, 200, nil) // kept alive
	}
	e.noKeepAlive()
	for range 20 {
		e.call("GET", "/api/local/ping", nil, 200, nil) // a new connection each
	}
	if status, body, _ := e.redeemCode(e.a.launch.issue()); status != 200 || !strings.Contains(body, e.a.token) {
		t.Fatalf("redeem = %d %s", status, body)
	}
	if status, body, _ := e.request("GET", "/api/local/proof?nonce="+strings.Repeat("ab", 16), nil, noToken); status != 200 {
		t.Fatalf("proof = %d %s", status, body)
	}
	if status, body, _ := e.request("GET", "/", nil, noToken); status != 200 || !strings.Contains(string(body), "<html") {
		t.Fatalf("GET / = %d", status)
	}
	s := e.openEvents(t.Context())
	s.nextNamed(t, "hello")

	before := e.a.store.Get().DeviceName
	host := strings.TrimPrefix(e.base, "http://")
	for i := range 10 {
		c, err := net.Dial("tcp4", host)
		if err != nil {
			t.Fatal(err)
		}
		if i%2 == 1 {
			_ = c.(*net.TCPConn).SetLinger(0) // closed with RST
		}
		body := fmt.Sprintf(`{"device_name":"orphan %d"}`, i)
		fmt.Fprintf(c, "PATCH /api/local/settings HTTP/1.1\r\nHost: %s\r\n%s: %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s",
			host, tokenHeader, e.a.token, len(body), body)
		c.Close()
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(300 * time.Millisecond)
	if after := e.a.store.Get().DeviceName; after != before {
		t.Fatalf("an orphaned request renamed the device from %q to %q", before, after)
	}
	if !strings.Contains(e.logText(), "couldn't tell which user opened the connection") {
		t.Errorf("no refusal logged:\n%s", e.logText())
	}
	e.call("GET", "/api/local/ping", nil, 200, nil) // and we still get through
}
