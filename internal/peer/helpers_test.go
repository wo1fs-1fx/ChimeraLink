package peer

import (
	"bufio"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"chimeralink/internal/identity"
	"chimeralink/internal/protocol"
)

func newIdentity(t *testing.T) *identity.Identity {
	t.Helper()
	id, err := identity.LoadOrCreate(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// shrink sets timing variables for one test and restores them afterwards. Call it
// before newEnv: a Server copies the variables when it is created.
func shrink(t *testing.T, vars map[*time.Duration]time.Duration) {
	t.Helper()
	for p, v := range vars {
		old := *p
		*p = v
		t.Cleanup(func() { *p = old })
	}
}

// fakeIPs lets loopback connections look as if they came from different IP addresses
// (keyed by the client's local address) for the per-IP limit on untrusted offers.
type fakeIPs struct {
	mu sync.Mutex
	m  map[string]string
}

// installFakeIPs replaces offerIPKey for one test (call it before newEnv).
func installFakeIPs(t *testing.T) *fakeIPs {
	f := &fakeIPs{m: make(map[string]string)}
	old := offerIPKey
	offerIPKey = func(remoteAddr string) string {
		f.mu.Lock()
		defer f.mu.Unlock()
		if ip, ok := f.m[remoteAddr]; ok {
			return ip
		}
		return remoteIP(remoteAddr)
	}
	t.Cleanup(func() { offerIPKey = old })
	return f
}

func (f *fakeIPs) set(c net.Conn, ip string) {
	f.mu.Lock()
	f.m[c.LocalAddr().String()] = ip
	f.mu.Unlock()
}

// dialFrom opens a TLS connection to addr presenting id's certificate from a local port
// that is mapped to ip before the connection exists, so the server's connection limits
// count it under ip too (set only takes effect after the accept). It returns the dial
// error (for example a refused connection) instead of failing the test.
func (f *fakeIPs) dialFrom(t *testing.T, addr string, id *identity.Identity, ip string) (*tls.Conn, error) {
	t.Helper()
	for attempt := 0; ; attempt++ {
		ln, err := net.Listen("tcp4", "127.0.0.1:0") // find a free port
		if err != nil {
			t.Fatal(err)
		}
		local := ln.Addr().(*net.TCPAddr)
		ln.Close()
		f.mu.Lock()
		f.m[local.String()] = ip
		f.mu.Unlock()
		d := &net.Dialer{LocalAddr: local, Timeout: 5 * time.Second}
		c, err := tls.DialWithDialer(d, "tcp4", addr, rawTLSConfig(id))
		if err != nil && errors.Is(err, syscall.EADDRINUSE) && attempt < 10 {
			continue // someone took the port in between
		}
		if err == nil {
			t.Cleanup(func() { c.Close() })
		}
		return c, err
	}
}

// rawTLSConfig is the TLS configuration of a raw client connection presenting id's
// certificate.
func rawTLSConfig(id *identity.Identity) *tls.Config {
	return &tls.Config{
		Certificates: []tls.Certificate{id.Certificate}, InsecureSkipVerify: true,
		MinVersion: tls.VersionTLS13, NextProtos: []string{"http/1.1"},
	}
}

// tryDial opens a TLS connection to addr presenting id's certificate, returning the
// error (for example a refused connection) instead of failing the test.
func tryDial(t *testing.T, addr string, id *identity.Identity) (*tls.Conn, error) {
	t.Helper()
	c, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp4", addr, rawTLSConfig(id))
	if err == nil {
		t.Cleanup(func() { c.Close() })
	}
	return c, err
}

// dialRaw opens a TLS connection to addr presenting id's certificate.
func dialRaw(t *testing.T, addr string, id *identity.Identity) *tls.Conn {
	t.Helper()
	c, err := tryDial(t, addr, id)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// openFDs returns how many file descriptors this process has open (-1 where that
// cannot be counted).
func openFDs() int {
	for _, dir := range []string{"/proc/self/fd", "/dev/fd"} {
		if entries, err := os.ReadDir(dir); err == nil {
			return len(entries)
		}
	}
	return -1
}

// waiters returns how many untrusted offers from the IP key wait for a read slot.
func (e *env) waiters(key string) int {
	p := &e.srv.offerIPs
	p.mu.Lock()
	defer p.mu.Unlock()
	if s := p.sems[key]; s != nil {
		return s.waiting
	}
	return 0
}

// conns returns how many connections the server has open from the IP key and in all.
func (e *env) conns(key string) (fromKey, all int) {
	return e.srv.ln.counts(key)
}

// startOffer sends the headers of an offer with the given Content-Length and its
// first byte on c, and leaves the rest to the test.
func startOffer(t *testing.T, c net.Conn, contentLength int) {
	t.Helper()
	_, err := fmt.Fprintf(c, "POST %s HTTP/1.1\r\nHost: peer\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n{",
		protocol.PathTransfers, contentLength)
	if err != nil {
		t.Fatal(err)
	}
}

// slowOffer dials as id, starts an offer of contentLength bytes and leaves it pending.
// With ips != nil the connection appears to come from ip.
func slowOffer(t *testing.T, addr string, id *identity.Identity, contentLength int, ips *fakeIPs, ip string) *tls.Conn {
	t.Helper()
	c := dialRaw(t, addr, id)
	if ips != nil {
		ips.set(c, ip)
	}
	startOffer(t, c, contentLength)
	return c
}

// readOfferAnswer reads one HTTP response from a raw connection.
func readOfferAnswer(t *testing.T, c net.Conn, br *bufio.Reader, timeout time.Duration) (*http.Response, protocol.OfferResponse) {
	t.Helper()
	if br == nil {
		br = bufio.NewReader(c)
	}
	c.SetReadDeadline(time.Now().Add(timeout))
	defer c.SetReadDeadline(time.Time{})
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("reading the answer: %v", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading the answer body: %v", err)
	}
	var out protocol.OfferResponse
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("answer %d %q: %v", resp.StatusCode, data, err)
	}
	return resp, out
}

// waitFor polls cond for up to 5 s.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// quietServers waits until the connection goroutines of earlier tests' servers have
// ended (they do shortly after their server closes), so a test can count its own.
func quietServers(t *testing.T) {
	t.Helper()
	waitFor(t, "connections of earlier tests to end", func() bool { return goroutinesIn("net/http.(*conn).serve") == 0 })
}

// goroutinesIn counts goroutines whose stack contains fn.
func goroutinesIn(fn string) int {
	buf := make([]byte, 1<<20)
	buf = buf[:runtime.Stack(buf, true)]
	n := 0
	for _, g := range strings.Split(string(buf), "\n\n") {
		if strings.Contains(g, fn) {
			n++
		}
	}
	return n
}

// trickle writes one space to c every interval until a write fails or stop closes.
func trickle(c net.Conn, interval time.Duration, stop <-chan struct{}) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			if _, err := c.Write([]byte(" ")); err != nil {
				return
			}
		}
	}
}

// scriptedPeer is a TLS server with a device identity that reads each request's
// headers and hands it to the test's script, which reads the body (or not) and then
// answers, drops the connection or hangs. It stands in for a misbehaving device.
type scriptedPeer struct {
	addr string
	ln   net.Listener
	done chan struct{}
	wg   sync.WaitGroup

	mu     sync.Mutex
	conns  map[net.Conn]bool
	closed bool
}

// peerScript handles one request; it returns false to close the connection.
type peerScript func(p *scriptedPeer, c net.Conn, req *http.Request) bool

func newScriptedPeer(t *testing.T, id *identity.Identity, script peerScript) *scriptedPeer {
	t.Helper()
	ln, err := tls.Listen("tcp4", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{id.Certificate}, ClientAuth: tls.RequireAnyClientCert,
		MinVersion: tls.VersionTLS13, NextProtos: []string{"http/1.1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	p := &scriptedPeer{addr: ln.Addr().String(), ln: ln, done: make(chan struct{}), conns: make(map[net.Conn]bool)}
	p.wg.Add(1)
	go p.serve(script)
	t.Cleanup(p.close)
	return p
}

func (p *scriptedPeer) serve(script peerScript) {
	defer p.wg.Done()
	for {
		c, err := p.ln.Accept()
		if err != nil {
			return
		}
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			c.Close()
			return
		}
		p.conns[c] = true
		p.wg.Add(1)
		p.mu.Unlock()
		go func() {
			defer p.wg.Done()
			defer c.Close()
			br := bufio.NewReader(c)
			for {
				req, err := http.ReadRequest(br)
				if err != nil || !script(p, c, req) {
					return
				}
			}
		}()
	}
}

// stopListening closes the listener: new connections are refused.
func (p *scriptedPeer) stopListening() { p.ln.Close() }

func (p *scriptedPeer) close() {
	p.mu.Lock()
	if !p.closed {
		p.closed = true
		close(p.done)
		p.ln.Close()
		for c := range p.conns {
			c.Close()
		}
	}
	p.mu.Unlock()
	p.wg.Wait()
}

// readBody reads a scripted request's body, answering "100 Continue" first if asked.
func readBody(c net.Conn, req *http.Request) bool {
	if req.Header.Get("Expect") == "100-continue" {
		if _, err := io.WriteString(c, "HTTP/1.1 100 Continue\r\n\r\n"); err != nil {
			return false
		}
	}
	_, err := io.Copy(io.Discard, req.Body)
	return err == nil
}

// writeAnswer writes a complete JSON response (kept alive).
func writeAnswer(c net.Conn, code int, body string) bool {
	_, err := fmt.Fprintf(c, "HTTP/1.1 %d %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s",
		code, http.StatusText(code), len(body), body)
	return err == nil
}
