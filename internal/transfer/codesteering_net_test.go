//go:build !windows

package transfer

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"chimeralink/internal/identity"
	"chimeralink/internal/protocol"
)

// The attack of TestSenderStaysWhereItVerified over real connections: the fake
// laptop makes the offer's request fail at its first address after learning the Mac's
// nonce there, by leaving a large offer's body unread and resetting the connection, or
// by stalling the TLS handshake of the connection that carries a small one.

// grindReceiverNonceFor finds a receiver nonce that gives the code target for a
// transfer from senderID to receiverID whose sender nonce is ns (about a million
// SHA-256 on every CPU): what a receiver that knew the sender's nonce in advance would
// do.
func grindReceiverNonceFor(t *testing.T, senderID, receiverID, ns, target string) string {
	t.Helper()
	want, err := strconv.ParseUint(strings.ReplaceAll(target, " ", ""), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	prefix := "chimeralink-sas-v1\n" + senderID + "\n" + receiverID + "\n" + ns + "\n"
	var found atomic.Pointer[string]
	var wg sync.WaitGroup
	for w := range runtime.NumCPU() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			buf := []byte(prefix + strings.Repeat("0", 64))
			var raw [32]byte
			raw[0] = byte(w)
			for i := uint64(0); found.Load() == nil && i < 100_000_000; i++ {
				binary.BigEndian.PutUint64(raw[24:], i)
				hex.Encode(buf[len(prefix):], raw[:])
				if sum := sha256.Sum256(buf); binary.BigEndian.Uint64(sum[:8])%1000000 == want {
					nonce := string(buf[len(prefix):])
					found.CompareAndSwap(nil, &nonce)
				}
			}
		}()
	}
	wg.Wait()
	if found.Load() == nil {
		t.Fatal("no nonce found")
	}
	return *found.Load()
}

// replayReceiver is the attacker's fake laptop (identity id) at two addresses. At the
// first it gives a verification answer, learns the Mac's nonce from the reveal (never
// answering it) and then breaks the offer's request so that it looks undelivered. At
// the second, if the Mac comes there with the nonce it revealed at the first, it
// answers with a nonce ground for the target code: the Mac would show target.
type replayReceiver struct {
	t      *testing.T
	id     *identity.Identity
	sender string // the Mac's device ID
	target string

	mu       sync.Mutex
	ns       string        // the Mac's nonce, learnt at the first address
	gotNs    chan struct{} // closed when ns is known
	nr2      string        // the nonce ground at the second address
	reached2 []string      // requests that reached the second address
	log      []string
}

func newReplayReceiver(t *testing.T, id *identity.Identity, sender, target string) *replayReceiver {
	return &replayReceiver{t: t, id: id, sender: sender, target: target, gotNs: make(chan struct{})}
}

func (e *replayReceiver) logf(format string, args ...any) {
	e.mu.Lock()
	e.log = append(e.log, fmt.Sprintf(format, args...))
	e.mu.Unlock()
}

func (e *replayReceiver) serveTLS(ln net.Listener) string {
	srv := &http.Server{Handler: http.HandlerFunc(e.serveSecond), TLSConfig: &tls.Config{
		Certificates: []tls.Certificate{e.id.Certificate}, ClientAuth: tls.RequireAnyClientCert,
		MinVersion: tls.VersionTLS13, NextProtos: []string{"http/1.1"},
	}}
	go func() { _ = srv.ServeTLS(ln, "", "") }()
	e.t.Cleanup(func() { srv.Close() })
	return ln.Addr().String()
}

// statusJSON is a receiver's status while it asks its user: its commitment to nr,
// and nr itself as earlier versions gave it.
func statusJSON(nr string) string {
	return fmt.Sprintf(`{"status":"pending","done_bytes":0,"sas_commit":%q,"sas_nonce":%q}`, protocol.SASCommitment(nr), nr)
}

// learnNonce takes the Mac's nonce from a reveal at the first address and never
// answers it.
func (e *replayReceiver) learnNonce(w http.ResponseWriter, r *http.Request) {
	var rev struct {
		Nonce string `json:"nonce"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&rev)
	e.mu.Lock()
	if e.ns == "" {
		e.ns = rev.Nonce
		close(e.gotNs)
	}
	e.mu.Unlock()
	e.logf("first address: learnt the Mac's nonce")
	<-r.Context().Done()
}

// serveSecond is the second address: it answers with a nonce ground for the target
// once it knows the Mac's nonce.
func (e *replayReceiver) serveSecond(w http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	e.reached2 = append(e.reached2, r.Method+" "+r.URL.Path)
	ns := e.ns
	e.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodPost && r.URL.Path == protocol.PathTransfers:
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	case r.Method == http.MethodGet && ns != "":
		e.mu.Lock()
		if e.nr2 == "" {
			e.nr2 = grindReceiverNonceFor(e.t, e.sender, e.id.ID, ns, e.target)
		}
		nr2 := e.nr2
		e.mu.Unlock()
		fmt.Fprint(w, statusJSON(nr2))
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/sas"):
		e.mu.Lock()
		nr2 := e.nr2
		e.mu.Unlock()
		fmt.Fprintf(w, `{"status":"pending","sas_nonce":%q}`, nr2)
	case r.Method == http.MethodDelete:
		fmt.Fprint(w, `{"status":"cancelled"}`)
	default:
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"status":"error","reason":"unknown transfer"}`)
	}
}

func (e *replayReceiver) secondRequests() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.reached2...)
}

// serveUnreadFirst is the first address for a large offer: a small receive buffer,
// the offer's body left unread until the Mac's nonce is known, then a reset (the
// offer was not completely written: unreachable).
func (e *replayReceiver) serveUnreadFirst() string {
	lc := net.ListenConfig{Control: func(network, address string, c syscall.RawConn) error {
		var serr error
		_ = c.Control(func(fd uintptr) {
			serr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF, 4096)
		})
		return serr
	}}
	ln, err := lc.Listen(context.Background(), "tcp4", "127.0.0.1:0")
	if err != nil {
		e.t.Fatal(err)
	}
	nr1 := protocol.NewSASNonce()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/transfers", func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-e.gotNs:
		case <-time.After(20 * time.Second):
		}
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			e.t.Error(err)
			return
		}
		if tc, ok := conn.(*tls.Conn); ok {
			if raw, ok := tc.NetConn().(*net.TCPConn); ok {
				_ = raw.SetLinger(0)
			}
		}
		_ = conn.Close() // RST: the Mac's write of the offer fails
		e.logf("first address: reset the offer's connection")
	})
	mux.HandleFunc("GET /api/v1/transfers/{id}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, statusJSON(nr1))
	})
	mux.HandleFunc("POST /api/v1/transfers/{id}/sas", e.learnNonce)
	mux.HandleFunc("DELETE /api/v1/transfers/{id}", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"status":"cancelled"}`)
	})
	srv := &http.Server{Handler: mux, TLSConfig: &tls.Config{
		Certificates: []tls.Certificate{e.id.Certificate}, ClientAuth: tls.RequireAnyClientCert,
		MinVersion: tls.VersionTLS13, NextProtos: []string{"http/1.1"},
	}}
	go func() { _ = srv.ServeTLS(ln, "", "") }()
	e.t.Cleanup(func() { srv.Close() })
	return ln.Addr().String()
}

// prepareMITM starts the Mac, the real laptop and the attacker: the attacker's fake Mac
// offers to the real laptop playing by the rules, so the laptop's prompt shows a code
// that the attacker knows, which it wants the Mac to show too.
func prepareMITM(t *testing.T, tn *testNet) (mac, laptop, fakeLaptop *node, laptopShows string) {
	t.Helper()
	mac = tn.add("Morgan's MacBook Pro")
	laptop = tn.add("linux-laptop")
	fakeLaptop = tn.add("linux-laptop") // the attacker's identity; its own server is not used
	fakeMac := tn.add("Morgan's MacBook Pro")
	note := writeTestFile(t, filepath.Join(fakeMac.root, "src", "report.csv"), []byte("a,b\n1,2\n"), 0o644, time.Time{})
	in, err := fakeMac.m.SendPaths(laptop.id.ID, []string{note})
	if err != nil {
		t.Fatal(err)
	}
	laptopShows = laptop.waitState(t, in, StatePending).VerifyCode
	return mac, laptop, fakeLaptop, laptopShows
}

// TestHostileReceiverCantReuseTheSendersNonce: the Mac sends a long text to the fake
// laptop, which has two addresses. At the first the attacker learns the Mac's nonce and
// then resets the offer's half-read connection (the offer looks undelivered); at the
// second it is ready to answer with a nonce ground for the laptop's code. The Mac never
// shows that code, and never goes to the second address.
func TestHostileReceiverCantReuseTheSendersNonce(t *testing.T) {
	tn := newNet(t)
	mac, _, fakeLaptop, laptopShows := prepareMITM(t, tn)
	e := newReplayReceiver(t, fakeLaptop.id, mac.id.ID, laptopShows)
	a1 := e.serveUnreadFirst()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	a2 := e.serveTLS(ln)
	fakeLaptop.setAddrs(a1, a2)

	out, err := mac.m.SendText(fakeLaptop.id.ID, strings.Repeat("x", protocol.MaxTextBytes-16))
	if err != nil {
		t.Fatal(err)
	}
	var s Snapshot
	waitFor(t, 30*time.Second, "a code or the end of the Mac's transfer", func() bool {
		s, _ = mac.m.Get(out)
		return s.VerifyCode != "" || s.State.Terminal()
	})
	e.mu.Lock()
	t.Logf("attacker: %q", e.log)
	e.mu.Unlock()
	if s.VerifyCode == laptopShows {
		t.Fatalf("the Mac shows %s, the code of the attacker's prompt on the real laptop", s.VerifyCode)
	}
	if got := e.secondRequests(); len(got) != 0 {
		t.Errorf("the Mac went on to the second address: %q", got)
	}
	t.Logf("the Mac's transfer: %s %q, code %q", s.State, s.Reason, s.VerifyCode)
}

// gatedConn holds Reads (so the TLS handshake) until open is closed, or until the
// connection is closed (the server closes it when the test ends).
type gatedConn struct {
	net.Conn
	open      chan struct{}
	closeOnce sync.Once
	closed    chan struct{}
}

func (c *gatedConn) Read(p []byte) (int, error) {
	select {
	case <-c.open:
	case <-c.closed:
		return 0, net.ErrClosed
	}
	return c.Conn.Read(p)
}

func (c *gatedConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

// stallListener stalls the TLS handshake of the first connection it accepts until it
// is reset; the others go through.
type stallListener struct {
	net.Listener
	mu    sync.Mutex
	n     int
	first *gatedConn
}

func (l *stallListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.n++
	g := &gatedConn{Conn: c, open: make(chan struct{}), closed: make(chan struct{})}
	if l.n == 1 {
		l.first = g
	} else {
		close(g.open)
	}
	return g, nil
}

// resetFirst resets the stalled first connection.
func (l *stallListener) resetFirst() {
	l.mu.Lock()
	g := l.first
	l.first = nil
	l.mu.Unlock()
	if g == nil {
		return
	}
	if tc, ok := g.Conn.(*net.TCPConn); ok {
		_ = tc.SetLinger(0)
	}
	_ = g.Close()
}

// TestHostileReceiverStallingTheOfferGetsNothing: the same with a short text. The
// attacker stalls the TLS handshake of the Mac's first connection to the first address
// (usually the offer's) while the status and the reveal arrive on others; once it knows
// the Mac's nonce it resets the stalled connection. Whether or not the guess was right,
// the Mac never shows the laptop's code and never goes to the second address.
func TestHostileReceiverStallingTheOfferGetsNothing(t *testing.T) {
	for round := range 3 {
		tn := newNet(t)
		mac, _, fakeLaptop, laptopShows := prepareMITM(t, tn)
		e := newReplayReceiver(t, fakeLaptop.id, mac.id.ID, laptopShows)
		raw, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		sl := &stallListener{Listener: raw}
		var wrongGuess atomic.Bool
		nr1 := protocol.NewSASNonce()
		mux := http.NewServeMux()
		mux.HandleFunc("POST /api/v1/transfers", func(w http.ResponseWriter, r *http.Request) {
			wrongGuess.Store(true) // the offer came on a connection that was not stalled
			_, _ = io.Copy(io.Discard, r.Body)
			<-r.Context().Done()
		})
		mux.HandleFunc("GET /api/v1/transfers/{id}", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Connection", "close") // never hand this connection to the offer
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, statusJSON(nr1))
		})
		mux.HandleFunc("POST /api/v1/transfers/{id}/sas", func(w http.ResponseWriter, r *http.Request) {
			sl.resetFirst()
			e.learnNonce(w, r)
		})
		mux.HandleFunc("DELETE /api/v1/transfers/{id}", func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"status":"cancelled"}`)
		})
		srv := &http.Server{Handler: mux, TLSConfig: &tls.Config{
			Certificates: []tls.Certificate{e.id.Certificate}, ClientAuth: tls.RequireAnyClientCert,
			MinVersion: tls.VersionTLS13, NextProtos: []string{"http/1.1"},
		}}
		go func() { _ = srv.ServeTLS(sl, "", "") }()
		t.Cleanup(func() { srv.Close() })
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		a2 := e.serveTLS(ln)
		fakeLaptop.setAddrs(raw.Addr().String(), a2)

		out, err := mac.m.SendText(fakeLaptop.id.ID, "hello")
		if err != nil {
			t.Fatal(err)
		}
		var s Snapshot
		waitFor(t, 30*time.Second, "a code or the end of the Mac's transfer", func() bool {
			s, _ = mac.m.Get(out)
			return s.VerifyCode != "" || s.State.Terminal() || wrongGuess.Load()
		})
		if s.VerifyCode == laptopShows {
			t.Fatalf("round %d: the Mac shows %s, the code of the attacker's prompt on the real laptop", round, s.VerifyCode)
		}
		if got := e.secondRequests(); len(got) != 0 {
			t.Errorf("round %d: the Mac went on to the second address: %q", round, got)
		}
		t.Logf("round %d: the Mac's transfer: %s %q, code %q (the stalled connection was the offer's: %v)",
			round, s.State, s.Reason, s.VerifyCode, !wrongGuess.Load())
		_ = mac.m.Cancel(out)
	}
}
