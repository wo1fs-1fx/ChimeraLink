package transfer

import (
	"crypto/tls"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"chimeralink/internal/identity"
	"chimeralink/internal/protocol"
)

// A sender's reveal of its verification nonce that doesn't reach the receiver (the
// connection breaks after it was written, or the receiver couldn't read it to its end)
// is sent again: the same nonce, to the same address, while the receiver's status shows
// that it still waits for a nonce to the commitment the sender got. Anything else
// still ends the verification at once.

// serveTLSWith serves h over TLS with id's certificate on a new loopback port, asking
// for a client certificate like the peer server, and returns its address.
func serveTLSWith(t *testing.T, id *identity.Identity, h http.Handler) string {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h, TLSConfig: &tls.Config{
		Certificates: []tls.Certificate{id.Certificate}, ClientAuth: tls.RequireAnyClientCert,
		MinVersion: tls.VersionTLS13, NextProtos: []string{"http/1.1"},
	}}
	go func() { _ = srv.ServeTLS(ln, "", "") }()
	t.Cleanup(func() { srv.Close() })
	return ln.Addr().String()
}

// resetConn hangs up the connection of a request at once (TCP reset), without an
// answer.
func resetConn(w http.ResponseWriter) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		return
	}
	c, _, err := hj.Hijack()
	if err != nil {
		return
	}
	if tc, ok := c.(interface{ NetConn() net.Conn }); ok {
		if tcp, ok := tc.NetConn().(*net.TCPConn); ok {
			_ = tcp.SetLinger(0)
		}
	}
	c.Close()
}

// revealFront serves the peer API of n's manager over TLS with n's identity (offers,
// status, reveals and DELETE, answered like the peer server answers them) and lets a
// test take over: onReveal gets each reveal's number (from 1) and nonce and handles it
// itself when it returns true; status, if set, changes the status answers.
type revealFront struct {
	n        *node
	onReveal func(i int, w http.ResponseWriter, senderID, id, nonce string) bool
	status   func(st protocol.StatusResponse) protocol.StatusResponse

	mu     sync.Mutex
	nonces []string // the nonces revealed, in order
}

// start makes the front n's only address.
func (f *revealFront) start(t *testing.T) {
	t.Helper()
	mux := http.NewServeMux()
	sender := func(r *http.Request) string { return identity.FingerprintCert(r.TLS.PeerCertificates[0]) }
	mux.HandleFunc("POST "+protocol.PathTransfers, func(w http.ResponseWriter, r *http.Request) {
		var o protocol.Offer
		if err := json.NewDecoder(r.Body).Decode(&o); err != nil {
			frontJSON(w, http.StatusBadRequest, map[string]string{"status": "error", "reason": "invalid offer"})
			return
		}
		code, resp := f.n.m.HandleOffer(r.Context(), sender(r), r.RemoteAddr, &o)
		frontJSON(w, code, resp)
	})
	mux.HandleFunc("GET "+protocol.PathTransfers+"/{id}", func(w http.ResponseWriter, r *http.Request) {
		st, ok := f.n.m.HandleStatus(sender(r), r.PathValue("id"))
		if !ok {
			frontJSON(w, http.StatusNotFound, map[string]string{"status": "error", "reason": "unknown transfer"})
			return
		}
		if f.status != nil {
			st = f.status(st)
		}
		frontJSON(w, http.StatusOK, st)
	})
	mux.HandleFunc("POST "+protocol.PathTransfers+"/{id}/sas", func(w http.ResponseWriter, r *http.Request) {
		var rev protocol.SASReveal
		_ = json.NewDecoder(io.LimitReader(r.Body, protocol.MaxSASRevealBytes)).Decode(&rev)
		f.mu.Lock()
		f.nonces = append(f.nonces, rev.Nonce)
		i := len(f.nonces)
		f.mu.Unlock()
		if f.onReveal != nil && f.onReveal(i, w, sender(r), r.PathValue("id"), rev.Nonce) {
			return
		}
		theirs, code, reason := f.n.m.HandleSAS(sender(r), r.PathValue("id"), rev.Nonce)
		if code != http.StatusOK {
			frontJSON(w, code, map[string]string{"status": "error", "reason": reason})
			return
		}
		frontJSON(w, http.StatusOK, protocol.SASAnswer{Status: protocol.StatusPending, SASNonce: theirs})
	})
	mux.HandleFunc("DELETE "+protocol.PathTransfers+"/{id}", func(w http.ResponseWriter, r *http.Request) {
		if !f.n.m.HandleCancel(sender(r), r.PathValue("id")) {
			frontJSON(w, http.StatusNotFound, map[string]string{"status": "error", "reason": "unknown transfer"})
			return
		}
		frontJSON(w, http.StatusOK, map[string]string{"status": "cancelled"})
	})
	f.n.setAddrs(serveTLSWith(t, f.n.id, mux))
}

// revealed returns the nonces revealed so far.
func (f *revealFront) revealed() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.nonces)
}

func frontJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// sameNonce fails unless the sender revealed exactly n nonces, all the same.
func sameNonce(t *testing.T, nonces []string, n int) {
	t.Helper()
	if len(nonces) != n || len(slices.Compact(slices.Sorted(slices.Values(nonces)))) != 1 {
		t.Errorf("the sender revealed %d nonces (%d different), want %d, all the same", len(nonces),
			len(slices.Compact(slices.Sorted(slices.Values(nonces)))), n)
	}
}

// TestLostRevealIsSentAgain: the Mac's reveal doesn't reach the laptop, which still
// waits for a nonce. The Mac sends the same nonce to the same address again, both
// screens show the same code, and the transfer goes through once the laptop's user
// accepts. (Earlier the send failed with "Couldn't set up the verification code with
// linux-laptop." although the laptop would have taken that nonce.)
func TestLostRevealIsSentAgain(t *testing.T) {
	cases := []struct {
		name string
		// setup serves the laptop's peer API and returns the nonces revealed to it.
		setup func(t *testing.T, laptop *node) func() []string
	}{
		{"the connection broke after the reveal was written", func(t *testing.T, laptop *node) func() []string {
			f := &revealFront{n: laptop, onReveal: func(i int, w http.ResponseWriter, _, _, _ string) bool {
				if i == 1 {
					resetConn(w) // before the laptop took the nonce
					return true
				}
				return false
			}}
			f.start(t)
			return f.revealed
		}},
		{"the laptop couldn't read the reveal to its end", func(t *testing.T, laptop *node) func() []string {
			// The peer server's answer to a reveal whose body was cut short or stalled,
			// which never reaches the manager.
			p := &sasProxy{Manager: laptop.m}
			var mu sync.Mutex
			var nonces []string
			p.reveal = func(senderID, id, nonce string) (string, int, string) {
				mu.Lock()
				nonces = append(nonces, nonce)
				first := len(nonces) == 1
				mu.Unlock()
				if first {
					return "", http.StatusBadRequest, "incomplete request"
				}
				return p.Manager.HandleSAS(senderID, id, nonce)
			}
			serveProxy(t, laptop, p)
			return func() []string {
				mu.Lock()
				defer mu.Unlock()
				return slices.Clone(nonces)
			}
		}},
		{"the first reveal reached the laptop late", func(t *testing.T, laptop *node) func() []string {
			// The first reveal's connection broke, and while the Mac found the laptop
			// still waiting and sent the nonce again, the first one got through after
			// all: the second gets 409, and the laptop's nonce is in its status.
			f := &revealFront{n: laptop}
			f.onReveal = func(i int, w http.ResponseWriter, senderID, id, _ string) bool {
				switch i {
				case 1:
					resetConn(w)
					return true
				case 2:
					late := f.revealed()[0]
					if _, code, reason := laptop.m.HandleSAS(senderID, id, late); code != http.StatusOK {
						t.Errorf("the late reveal: %d %q", code, reason)
					}
				}
				return false // the manager answers: 409 for the second reveal
			}
			f.start(t)
			return f.revealed
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tn := newNet(t)
			mac := tn.add("Morgan's MacBook Pro")
			laptop := tn.add("linux-laptop")
			revealed := tc.setup(t, laptop)
			id, err := mac.m.SendText(laptop.id.ID, "hello")
			if err != nil {
				t.Fatal(err)
			}
			var s Snapshot
			waitFor(t, 20*time.Second, "the Mac's transfer shows a code or ends", func() bool {
				s, _ = mac.m.Get(id)
				return s.VerifyCode != "" || s.State.Terminal()
			})
			if s.VerifyCode == "" {
				t.Fatalf("Mac: %s %q after %d reveal(s); the laptop was waiting for that nonce", s.State, s.Reason, len(revealed()))
			}
			ls := laptop.waitState(t, id, StatePending)
			if ls.VerifyCode != s.VerifyCode || s.State != StateWaiting {
				t.Errorf("the Mac shows %q (%s), the laptop %q", s.VerifyCode, s.State, ls.VerifyCode)
			}
			sameNonce(t, revealed(), 2)
			if err := laptop.m.Accept(id, false); err != nil {
				t.Fatal(err)
			}
			if s := mac.waitTerminal(t, id); s.State != StateDone {
				t.Errorf("Mac: %s %q", s.State, s.Reason)
			}
			if s := laptop.waitTerminal(t, id); s.State != StateDone || s.Text != "hello" {
				t.Errorf("laptop: %s %q %q", s.State, s.Reason, s.Text)
			}
		})
	}
}

// TestFailedRevealNotSentAgain: a reveal is sent again only when it didn't reach the
// receiver and the receiver still waits for a nonce to the same commitment. One the
// receiver refused while it still waits, or one whose receiver then shows another
// commitment, ends the verification at once: the send fails without a code and the
// offer is taken back.
func TestFailedRevealNotSentAgain(t *testing.T) {
	for _, tc := range []struct {
		name        string
		onReveal    func(i int, w http.ResponseWriter, _, _, _ string) bool
		otherCommit bool // after the reveal the status shows another commitment
	}{
		{"refused", func(_ int, w http.ResponseWriter, _, _, _ string) bool {
			frontJSON(w, http.StatusBadRequest, map[string]string{"status": "error", "reason": "the verification failed"})
			return true // the laptop still waits
		}, false},
		{"lost, and then another commitment", func(_ int, w http.ResponseWriter, _, _, _ string) bool {
			resetConn(w)
			return true
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tn := newNet(t)
			mac := tn.add("Morgan's MacBook Pro")
			laptop := tn.add("linux-laptop")
			f := &revealFront{n: laptop, onReveal: tc.onReveal}
			if tc.otherCommit {
				other := protocol.SASCommitment(protocol.NewSASNonce())
				f.status = func(st protocol.StatusResponse) protocol.StatusResponse {
					if st.SASCommit != "" && len(f.revealed()) > 0 {
						st.SASCommit = other
					}
					return st
				}
			}
			f.start(t)
			id, err := mac.m.SendText(laptop.id.ID, "hello")
			if err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			s := mac.waitTerminal(t, id)
			if s.State != StateFailed || s.Reason != "Couldn't set up the verification code with linux-laptop." || s.VerifyCode != "" {
				t.Errorf("Mac: %s %q code %q", s.State, s.Reason, s.VerifyCode)
			}
			sameNonce(t, f.revealed(), 1)
			waitFor(t, 5*time.Second, "the offer taken back", func() bool {
				laptop.m.mu.Lock()
				defer laptop.m.mu.Unlock()
				return len(laptop.m.verifying) == 0
			})
			unpublished(t, laptop, id)
			if d := time.Since(start); d > 5*time.Second {
				t.Errorf("took %v", d)
			}
		})
	}
}
