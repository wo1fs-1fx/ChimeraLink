package peer

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"chimeralink/internal/protocol"
)

// slots returns how many trusted and untrusted offer bodies the server is reading.
func (e *env) slots() (trusted, untrusted int) {
	return len(e.srv.trustedOffers), len(e.srv.untrustedOffers)
}

// Slow untrusted connections fill the untrusted slots, but a trusted device's
// offer is still read and answered at once, and another untrusted offer is answered
// "busy" (without its body being read) once the wait is over.
func TestSlowUntrustedOffersDontBlockTrusted(t *testing.T) {
	shrink(t, map[*time.Duration]time.Duration{&untrustedOfferWait: 300 * time.Millisecond, &untrustedOfferIdle: time.Minute})
	ips := installFakeIPs(t)
	e := newEnv(t)
	e.h.trusted = func(id string) bool { return id == e.client.ID }
	evil := newIdentity(t)
	if n := cap(e.srv.untrustedOffers); n != 2 {
		t.Errorf("%d untrusted offers are read at a time, want 2", n)
	}
	if n := cap(e.srv.trustedOffers); n != 4 {
		t.Errorf("%d trusted offers are read at a time, want 4", n)
	}
	for i := range maxUntrustedOfferReads {
		slowOffer(t, e.addr, evil, 1_000_000, ips, fmt.Sprintf("10.0.0.%d", i+1))
	}
	waitFor(t, "slow offers to fill the untrusted slots", func() bool { _, u := e.slots(); return u == maxUntrustedOfferReads })

	start := time.Now()
	resp, err := e.c.Offer(context.Background(), e.addr, e.server.ID, &protocol.Offer{TransferID: protocol.NewID()})
	if err != nil || resp.Status != protocol.StatusAccepted {
		t.Fatalf("trusted offer under attack: %+v, %v", resp, err)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("trusted offer took %v", d)
	}

	other := newIdentity(t)
	oc := NewClient(other)
	defer oc.CloseIdle()
	start = time.Now()
	resp, err = oc.Offer(context.Background(), e.addr, e.server.ID, &protocol.Offer{TransferID: protocol.NewID()})
	d := time.Since(start)
	if err != nil || resp.Status != protocol.StatusBusy || resp.Reason != "" || resp.Token != "" {
		t.Fatalf("untrusted offer while the slots are full: %+v, %v (want busy, no reason)", resp, err)
	}
	if d < 250*time.Millisecond || d > 3*time.Second {
		t.Errorf("busy answer after %v, want about the 300 ms wait", d)
	}
	if n := e.h.offersFrom(other.ID); n != 0 {
		t.Errorf("the busy offer reached the handler %d times", n)
	}
	if n := e.h.offersFrom(evil.ID); n != 0 {
		t.Errorf("slow offers reached the handler %d times", n)
	}
}

// At most one untrusted offer per remote IP is read at a time (so one address cannot
// take the whole pool of 2); another from the same IP is answered "busy" although a
// slot is free, while another IP gets that slot at once.
func TestUntrustedOffersPerIPLimit(t *testing.T) {
	shrink(t, map[*time.Duration]time.Duration{
		&untrustedOfferWait: 300 * time.Millisecond, &untrustedOfferIdle: time.Minute, &drainTimeout: 100 * time.Millisecond,
	})
	ips := installFakeIPs(t)
	e := newEnv(t)
	evil := newIdentity(t)
	for range maxOfferReadsPerIP {
		slowOffer(t, e.addr, evil, 1000, ips, "10.0.0.1")
	}
	waitFor(t, "a slow offer from one IP", func() bool { _, u := e.slots(); return u == maxOfferReadsPerIP })
	if maxOfferReadsPerIP >= maxUntrustedOfferReads {
		t.Fatalf("one IP may take all %d untrusted read slots", maxUntrustedOfferReads)
	}

	next := slowOffer(t, e.addr, evil, 1000, ips, "10.0.0.1")
	start := time.Now()
	resp, out := readOfferAnswer(t, next, nil, 5*time.Second)
	if d := time.Since(start); d < 250*time.Millisecond || d > 3*time.Second {
		t.Errorf("another offer from one IP answered after %v, want about the 300 ms wait", d)
	}
	if resp.StatusCode != http.StatusOK || out.Status != protocol.StatusBusy || out.Reason != "" {
		t.Errorf("another offer from one IP: %d %+v, want 200 busy", resp.StatusCode, out)
	}
	if !resp.Close {
		t.Error("the busy answer keeps the connection (and its unread body) alive")
	}
	if _, u := e.slots(); u != maxOfferReadsPerIP {
		t.Errorf("%d untrusted slots in use, want %d", u, maxOfferReadsPerIP)
	}

	// Another IP is read at once.
	oc := NewClient(newIdentity(t)) // from 127.0.0.1
	defer oc.CloseIdle()
	start = time.Now()
	if r, err := oc.Offer(context.Background(), e.addr, e.server.ID, &protocol.Offer{TransferID: protocol.NewID()}); err != nil || r.Status != protocol.StatusAccepted {
		t.Errorf("untrusted offer from another IP: %+v, %v", r, err)
	} else if d := time.Since(start); d > time.Second {
		t.Errorf("untrusted offer from another IP took %v", d)
	}
	slowOffer(t, e.addr, evil, 1000, ips, "10.0.0.2")
	waitFor(t, "an offer from another IP to be read", func() bool { _, u := e.slots(); return u == maxOfferReadsPerIP+1 })
}

// Waiting for a slot is bounded for every class, never forever: many queued offers all
// get "busy" within the wait, nothing keeps waiting afterwards, and a freed slot is
// used again.
func TestOfferSlotWaitsAreBounded(t *testing.T) {
	shrink(t, map[*time.Duration]time.Duration{
		&untrustedOfferWait: 300 * time.Millisecond, &trustedOfferWait: 400 * time.Millisecond,
		&untrustedOfferIdle: time.Minute, &offerReadTimeout: time.Minute, &drainTimeout: 100 * time.Millisecond,
	})
	ips := installFakeIPs(t)
	e := newEnv(t)
	e.h.trusted = func(id string) bool { return id == e.client.ID }
	evil := newIdentity(t)
	var held []net.Conn
	for i := range maxUntrustedOfferReads {
		held = append(held, slowOffer(t, e.addr, evil, 1000, ips, fmt.Sprintf("10.0.1.%d", i)))
	}
	for range maxTrustedOfferReads {
		slowOffer(t, e.addr, e.client, 1000, nil, "") // trusted: their own slots
	}
	waitFor(t, "all slots to be taken", func() bool {
		tr, u := e.slots()
		return tr == maxTrustedOfferReads && u == maxUntrustedOfferReads
	})

	var wg sync.WaitGroup
	type result struct {
		status protocol.Status
		err    error
		took   time.Duration
	}
	results := make(chan result, 13)
	offer := func(c *Client) {
		defer wg.Done()
		start := time.Now()
		r, err := c.Offer(context.Background(), e.addr, e.server.ID, &protocol.Offer{TransferID: protocol.NewID()})
		results <- result{r.Status, err, time.Since(start)}
	}
	for range 12 {
		c := NewClient(newIdentity(t))
		defer c.CloseIdle()
		wg.Add(1)
		go offer(c)
	}
	wg.Add(1)
	go offer(e.c) // trusted, but the trusted slots are full too
	wg.Wait()
	close(results)
	for r := range results {
		if r.err != nil || r.status != protocol.StatusBusy {
			t.Errorf("queued offer: %s, %v (want busy)", r.status, r.err)
		}
		if r.took > 3*time.Second {
			t.Errorf("queued offer waited %v", r.took)
		}
	}
	waitFor(t, "no request to wait for a slot any more", func() bool { return goroutinesIn("(*Server).acquire") == 0 })

	// Freed slots are used again.
	for _, c := range held {
		c.Close()
	}
	waitFor(t, "untrusted slots to be released", func() bool { _, u := e.slots(); return u == 0 })
	oc := NewClient(newIdentity(t))
	defer oc.CloseIdle()
	if r, err := oc.Offer(context.Background(), e.addr, e.server.ID, &protocol.Offer{TransferID: protocol.NewID()}); err != nil || r.Status != protocol.StatusAccepted {
		t.Errorf("offer after the slots were freed: %+v, %v", r, err)
	}
}

// Closing the server ends every wait for a slot at once.
func TestCloseEndsOfferWaits(t *testing.T) {
	e := newEnv(t) // default (long) waits
	e.h.trusted = func(id string) bool { return id == e.client.ID }
	for range maxTrustedOfferReads {
		slowOffer(t, e.addr, e.client, 1000, nil, "")
	}
	waitFor(t, "trusted slots to be taken", func() bool { tr, _ := e.slots(); return tr == maxTrustedOfferReads })
	slowOffer(t, e.addr, e.client, 1000, nil, "")
	waitFor(t, "an offer to wait for a slot", func() bool { return goroutinesIn("(*Server).acquire") == 1 })
	e.srv.Close()
	waitFor(t, "the wait to end after Close", func() bool { return goroutinesIn("(*Server).acquire") == 0 })
}

// Untrusted senders must send Content-Length; trusted ones may stream an offer.
func TestUntrustedOfferNeedsContentLength(t *testing.T) {
	e := newEnv(t)
	trustedID := e.client.ID
	e.h.trusted = func(id string) bool { return id == trustedID }
	post := func(c *http.Client) (*http.Response, string) {
		req, _ := http.NewRequest(http.MethodPost, "https://"+e.addr+protocol.PathTransfers, nil)
		req.Body = io.NopCloser(strings.NewReader(`{"transfer_id":"` + protocol.NewID() + `"}`))
		req.ContentLength = -1 // chunked
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		return resp, string(data)
	}
	resp, body := post(rawClient(newIdentity(t)))
	if resp.StatusCode != http.StatusLengthRequired || !strings.Contains(body, "Content-Length required") || !resp.Close {
		t.Errorf("untrusted chunked offer: %d %s close=%v, want 411", resp.StatusCode, body, resp.Close)
	}
	resp, body = post(rawClient(e.client))
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, `"accepted"`) {
		t.Errorf("trusted chunked offer: %d %s", resp.StatusCode, body)
	}

	// A Handler that is no TrustChecker trusts nobody, and one that is no
	// OfferPrechecker has every offer read.
	plain := NewServer(e.server, struct{ Handler }{e.h}, t.Logf)
	if plain.trust != nil {
		t.Error("a plain Handler counts as a TrustChecker")
	}
	if plain.pre != nil {
		t.Error("a plain Handler counts as an OfferPrechecker")
	}
	if NewServer(e.server, e.h, t.Logf).pre == nil {
		t.Error("the fake Handler's PrecheckOffer is not used")
	}
}

// Untrusted offer bodies have a short idle timeout and a total limit that depends on
// their size; trusted ones keep the longer limits.
func TestUntrustedOfferReadLimits(t *testing.T) {
	shrink(t, map[*time.Duration]time.Duration{
		&untrustedOfferIdle: 300 * time.Millisecond, &untrustedOfferBase: 600 * time.Millisecond,
		&drainTimeout: 100 * time.Millisecond,
	})
	e := newEnv(t)
	trustedID := e.client.ID
	e.h.trusted = func(id string) bool { return id == trustedID }
	evil := newIdentity(t)

	// A stall longer than the idle timeout.
	c := slowOffer(t, e.addr, evil, 1000, nil, "")
	start := time.Now()
	resp, out := readOfferAnswer(t, c, nil, 5*time.Second)
	if d := time.Since(start); resp.StatusCode != http.StatusRequestTimeout || out.Status != protocol.StatusError || !resp.Close || d > 3*time.Second {
		t.Errorf("stalled untrusted offer: %d %+v close=%v after %v", resp.StatusCode, out, resp.Close, d)
	}

	// Trickling below the idle timeout is cut off by the total limit (600 ms + 1000
	// bytes at 256 KiB/s).
	stop := make(chan struct{})
	defer close(stop)
	c = slowOffer(t, e.addr, evil, 1000, nil, "")
	go trickle(c, 50*time.Millisecond, stop)
	start = time.Now()
	resp, _ = readOfferAnswer(t, c, nil, 5*time.Second)
	if d := time.Since(start); resp.StatusCode != http.StatusRequestTimeout || d < 500*time.Millisecond || d > 3*time.Second {
		t.Errorf("trickling untrusted offer: %d after %v, want 408 after about 600 ms", resp.StatusCode, d)
	}
	waitFor(t, "the slots to be released", func() bool { tr, u := e.slots(); return tr == 0 && u == 0 })

	// A trusted sender trickling for longer than that is read to the end.
	tc := dialRaw(t, e.addr, e.client)
	id := protocol.NewID()
	body := `{"transfer_id":"` + id + `"}`
	fmt.Fprintf(tc, "POST %s HTTP/1.1\r\nHost: peer\r\nContent-Length: %d\r\n\r\n", protocol.PathTransfers, len(body))
	for i := range len(body) {
		time.Sleep(time.Second / time.Duration(len(body)))
		tc.Write([]byte{body[i]})
	}
	resp, out = readOfferAnswer(t, tc, bufio.NewReader(tc), 5*time.Second)
	if resp.StatusCode != http.StatusOK || out.Status != protocol.StatusAccepted {
		t.Errorf("slow trusted offer: %d %+v", resp.StatusCode, out)
	}
}
