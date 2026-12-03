package peer

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"chimeralink/internal/protocol"
)

// readCounter is a request body that counts the Read calls made on it.
type readCounter struct {
	r     io.Reader
	reads atomic.Int64
}

func (b *readCounter) Read(p []byte) (int, error) {
	b.reads.Add(1)
	return b.r.Read(p)
}

func (b *readCounter) Close() error { return nil }

var notReceiving = protocol.OfferResponse{Status: protocol.StatusDeclined, Reason: "Server isn't receiving files right now."}

// Server side: when the Handler's precheck turns an offer down, the
// server answers with the Handler's answer without a single Read of the body (so it is
// neither read nor decoded), without calling HandleOffer and without taking a slot,
// and closes the connection afterwards.
func TestPrecheckRefusalDoesNotReadTheBody(t *testing.T) {
	sid, evil := newIdentity(t), newIdentity(t)
	h := &fakeHandler{info: protocol.DeviceInfo{ID: sid.ID, Name: "Server", Protocol: protocol.Version}}
	h.precheck = func(string, string, int64) (protocol.OfferResponse, bool) { return notReceiving, false }
	s := NewServer(sid, h, t.Logf) // not started: its routes are called directly
	cert, err := x509.ParseCertificate(evil.Certificate.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, size := range []int64{protocol.MaxOfferBytes, 40 << 20, 300 << 10, 1000} {
		// A valid offer: had it been decoded, HandleOffer would have accepted it.
		body := &readCounter{r: strings.NewReader(`{"transfer_id":"` + protocol.NewID() + `"}`)}
		req := httptest.NewRequest(http.MethodPost, protocol.PathTransfers, body)
		req.ContentLength = size
		req.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{cert}}
		rec := httptest.NewRecorder()
		s.routes().ServeHTTP(rec, req)

		if n := body.reads.Load(); n != 0 {
			t.Errorf("size %d: the body was read %d times", size, n)
		}
		var out protocol.OfferResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != http.StatusOK || out != notReceiving {
			t.Errorf("size %d: answer %d %q (%v), want 200 %+v", size, rec.Code, rec.Body.String(), err, notReceiving)
		}
		if rec.Header().Get("Connection") != "close" {
			t.Errorf("size %d: the connection with the unread body is kept alive", size)
		}
		if last := h.lastPrecheck(); last != (precheckCall{evil.ID, req.RemoteAddr, size}) {
			t.Errorf("size %d: precheck called with %+v", size, last)
		}
	}
	if n := h.offersFrom(evil.ID); n != 0 {
		t.Errorf("refused offers reached HandleOffer %d times", n)
	}
	if len(s.untrustedOffers) != 0 || len(s.trustedOffers) != 0 || len(s.offerIPs.sems) != 0 {
		t.Error("a refused offer took a slot")
	}
}

// Over a real connection: the refusal arrives before the body has been sent (60 MiB
// announced, a few bytes of garbage sent), so the server cannot have waited for it or
// decoded it, and the connection is closed soon after.
func TestPrecheckRefusalAnswersBeforeTheBodyArrives(t *testing.T) {
	shrink(t, map[*time.Duration]time.Duration{&untrustedOfferIdle: time.Minute, &drainTimeout: 300 * time.Millisecond})
	e := newEnv(t)
	e.h.precheck = func(string, string, int64) (protocol.OfferResponse, bool) { return notReceiving, false }
	evil := newIdentity(t)
	for _, size := range []int{60 << 20, 1000} {
		c := dialRaw(t, e.addr, evil)
		fmt.Fprintf(c, "POST %s HTTP/1.1\r\nHost: peer\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n{not json",
			protocol.PathTransfers, size)
		start := time.Now()
		resp, out := readOfferAnswer(t, c, nil, 5*time.Second)
		// Without the precheck this would be a slot, a 1-minute read deadline and then
		// 408 (or 400 for the garbage). An unread rest below 256 KiB is discarded for at
		// most drainTimeout before the answer.
		if d := time.Since(start); d > time.Second {
			t.Errorf("CL %d: answered after %v, want at once", size, d)
		}
		if resp.StatusCode != http.StatusOK || out != notReceiving || !resp.Close {
			t.Errorf("CL %d: %d %+v close=%v, want 200 %+v and a closed connection", size, resp.StatusCode, out, resp.Close, notReceiving)
		}
		if last := e.h.lastPrecheck(); last != (precheckCall{evil.ID, c.LocalAddr().String(), int64(size)}) {
			t.Errorf("CL %d: precheck called with %+v", size, last)
		}
		c.SetReadDeadline(time.Now().Add(5 * time.Second))
		start = time.Now()
		if n, err := c.Read(make([]byte, 1)); err == nil {
			t.Errorf("CL %d: %d more bytes after the answer", size, n)
		} else if d := time.Since(start); d > 3*time.Second {
			t.Errorf("CL %d: the connection was closed %v after the answer", size, d)
		}
	}
	if n := e.h.offersFrom(evil.ID); n != 0 {
		t.Errorf("refused offers reached HandleOffer %d times", n)
	}
	if tr, u := e.slots(); tr != 0 || u != 0 {
		t.Errorf("slots in use: %d trusted, %d untrusted", tr, u)
	}
}

// The precheck comes before the wait for a read slot: with this IP's slots held by slow
// offers, a refused offer is answered at once (not "busy" after the wait) and never
// waits; an offer the precheck lets through waits as before.
func TestPrecheckComesBeforeTheSlotWait(t *testing.T) {
	shrink(t, map[*time.Duration]time.Duration{&untrustedOfferWait: 1500 * time.Millisecond, &untrustedOfferIdle: time.Minute})
	e := newEnv(t)
	var refuse atomic.Bool
	e.h.precheck = func(string, string, int64) (protocol.OfferResponse, bool) {
		if refuse.Load() {
			return notReceiving, false
		}
		return protocol.OfferResponse{}, true
	}
	evil := newIdentity(t)
	for range maxOfferReadsPerIP {
		slowOffer(t, e.addr, evil, 1000, nil, "")
	}
	waitFor(t, "the IP's read slots to be taken", func() bool { _, u := e.slots(); return u == maxOfferReadsPerIP })
	refuse.Store(true)
	oc := NewClient(newIdentity(t))
	defer oc.CloseIdle()
	for range 6 { // more than the IP may have waiting: none of them waits
		start := time.Now()
		resp, err := oc.Offer(context.Background(), e.addr, e.server.ID, &protocol.Offer{TransferID: protocol.NewID()})
		if err != nil || resp != notReceiving {
			t.Fatalf("refused offer: %+v, %v", resp, err)
		}
		if d := time.Since(start); d > time.Second {
			t.Errorf("refused offer answered after %v, want at once", d)
		}
		if g := goroutinesIn("(*Server).acquire"); g != 0 {
			t.Errorf("%d offers wait for a slot", g)
		}
	}
	refuse.Store(false)
	start := time.Now()
	resp, err := oc.Offer(context.Background(), e.addr, e.server.ID, &protocol.Offer{TransferID: protocol.NewID()})
	if d := time.Since(start); err != nil || resp.Status != protocol.StatusBusy || resp.Reason != "" || d < time.Second {
		t.Errorf("offer let through by the precheck: %+v, %v after %v; want busy after the 1.5 s wait", resp, err, d)
	}
}

// Every sender is prechecked (trusted ones too, with -1 for a body without
// Content-Length), with the address HandleOffer sees; an offer the precheck lets
// through is read and decided by HandleOffer as before.
func TestPrecheckSeesEverySender(t *testing.T) {
	e := newEnv(t)
	trustedID := e.client.ID
	e.h.trusted = func(id string) bool { return id == trustedID }
	stranger := newIdentity(t)
	e.h.precheck = func(senderID, _ string, _ int64) (protocol.OfferResponse, bool) {
		if senderID == stranger.ID {
			return protocol.OfferResponse{Status: protocol.StatusDeclined, Reason: "Server only accepts files from trusted devices."}, false
		}
		return protocol.OfferResponse{}, true
	}
	last := e.h.lastPrecheck

	// Trusted, through the Client (Content-Length set).
	offer := &protocol.Offer{TransferID: protocol.NewID()}
	data, _ := json.Marshal(offer)
	if resp, err := e.c.Offer(context.Background(), e.addr, e.server.ID, offer); err != nil || resp.Status != protocol.StatusAccepted {
		t.Fatalf("trusted offer: %+v, %v", resp, err)
	}
	e.h.mu.Lock()
	handled := e.h.lastAddr
	e.h.mu.Unlock()
	if got := last(); got.senderID != trustedID || got.remoteAddr != handled || got.size != int64(len(data)) {
		t.Errorf("trusted offer prechecked as %+v; want %s, %s, %d", got, trustedID, handled, len(data))
	}

	// Trusted, streamed without Content-Length.
	req, _ := http.NewRequest(http.MethodPost, "https://"+e.addr+protocol.PathTransfers, nil)
	req.Body = io.NopCloser(strings.NewReader(`{"transfer_id":"` + protocol.NewID() + `"}`))
	req.ContentLength = -1
	resp, err := rawClient(e.client).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || last().size != -1 {
		t.Errorf("chunked trusted offer: %d, prechecked as %+v (want size -1)", resp.StatusCode, last())
	}

	// Another untrusted device is let through; the refused one gets the answer.
	oc := NewClient(newIdentity(t))
	defer oc.CloseIdle()
	if r, err := oc.Offer(context.Background(), e.addr, e.server.ID, &protocol.Offer{TransferID: protocol.NewID()}); err != nil || r.Status != protocol.StatusAccepted {
		t.Errorf("untrusted offer let through: %+v, %v", r, err)
	}
	sc := NewClient(stranger)
	defer sc.CloseIdle()
	r, err := sc.Offer(context.Background(), e.addr, e.server.ID, &protocol.Offer{TransferID: protocol.NewID()})
	if err != nil || r.Status != protocol.StatusDeclined || !strings.Contains(r.Reason, "trusted devices") {
		t.Errorf("refused offer: %+v, %v", r, err)
	}
	if n := e.h.offersFrom(stranger.ID); n != 0 {
		t.Errorf("the refused offer reached HandleOffer %d times", n)
	}
}

// A real sender writing a large offer gets the precheck's answer (not a reset that
// would look like "unreachable"), however large the body it is still writing.
func TestPrecheckRefusalReachesTheSender(t *testing.T) {
	e := newEnv(t)
	busy := protocol.OfferResponse{Status: protocol.StatusBusy, Reason: "Server is busy - try again in a moment."}
	e.h.precheck = func(string, string, int64) (protocol.OfferResponse, bool) { return busy, false }
	oc := NewClient(newIdentity(t))
	defer oc.CloseIdle()
	for _, size := range []int{0, 100 << 10, 300 << 10, 16 << 20, 60 << 20} {
		for range 3 {
			offer := &protocol.Offer{TransferID: protocol.NewID(), Kind: protocol.KindText, Text: strings.Repeat("x", size)}
			start := time.Now()
			resp, err := oc.Offer(context.Background(), e.addr, e.server.ID, offer)
			if err != nil || resp != busy {
				t.Errorf("%d-byte offer: %+v, %v; want %+v", size, resp, err, busy)
			}
			if d := time.Since(start); d > 5*time.Second {
				t.Errorf("%d-byte offer answered after %v", size, d)
			}
		}
	}
}

// A precheck refusal never tells the sender "accepted" and never carries a token.
func TestPrecheckRefusalIsNeverAnAcceptance(t *testing.T) {
	e := newEnv(t)
	var answer atomic.Value
	e.h.precheck = func(string, string, int64) (protocol.OfferResponse, bool) {
		return answer.Load().(protocol.OfferResponse), false
	}
	for _, tc := range []struct{ precheck, want protocol.OfferResponse }{
		{protocol.OfferResponse{Status: protocol.StatusAccepted, Token: "tok"}, protocol.OfferResponse{Status: protocol.StatusBusy}},
		{protocol.OfferResponse{}, protocol.OfferResponse{Status: protocol.StatusBusy}},
		{protocol.OfferResponse{Status: protocol.StatusBusy, Reason: "Server is busy", Token: "tok"}, protocol.OfferResponse{Status: protocol.StatusBusy, Reason: "Server is busy"}},
		{notReceiving, notReceiving},
	} {
		answer.Store(tc.precheck)
		resp, err := e.c.Offer(context.Background(), e.addr, e.server.ID, &protocol.Offer{TransferID: protocol.NewID()})
		if err != nil || resp != tc.want {
			t.Errorf("precheck %+v: sender got %+v, %v; want %+v", tc.precheck, resp, err, tc.want)
		}
	}
	if n := e.h.offersFrom(e.client.ID); n != 0 {
		t.Errorf("refused offers reached HandleOffer %d times", n)
	}
}
