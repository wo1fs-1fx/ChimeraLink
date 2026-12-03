package transfer

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"chimeralink/internal/identity"
	"chimeralink/internal/peer"
	"chimeralink/internal/protocol"
)

// Attacks on the verification code by a device in the middle that answers for the
// laptop when the user sends from the Mac, and offers to the real laptop under the
// Mac's name. It wins if the two screens the user compares show the same code: the
// Mac's (its transfer to the fake laptop) and the real laptop's prompt (the fake Mac's
// offer). These tests speak the peer API in raw JSON.

// steerDo sends a request with an optional JSON body to another node's peer API as
// node from (with from's client certificate) and returns the status code and the
// body. Cancelling ctx hangs up.
func steerDo(ctx context.Context, from, to *node, method, path string, body any) (int, []byte, error) {
	var rd io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rd = bytes.NewReader(data)
	}
	c := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{
		TLSClientConfig:   &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{from.id.Certificate}},
		DisableKeepAlives: true,
	}}
	req, err := http.NewRequestWithContext(ctx, method, "https://"+to.addr()+path, rd)
	if err != nil {
		return 0, nil, err
	}
	resp, err := c.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	return resp.StatusCode, out, err
}

// steerOffer is a text offer from `from` in raw JSON. It also carries a sender's
// commitment to ns, which receivers that commit to their own nonce first ignore.
func steerOffer(from *node, id, ns string) map[string]any {
	return map[string]any{
		"transfer_id": id, "sender": from.info(), "kind": "text", "text": "hello", "total_size": 5,
		"sas_commit": protocol.SASCommitment(ns),
	}
}

// TestSenderCantLearnTheCodeUnseen: a device offering under the Mac's name wants the
// laptop's prompt to show the code that the Mac shows. It may try again and again, but
// it learns the code of a try only once the laptop's prompt shows it: before the
// sender revealed its own nonce the status gives only the laptop's commitment, and
// the answer to the reveal, which carries the laptop's nonce, comes after the prompt
// was published. Taking prompts back (DELETE, or hanging up) doesn't make room for
// more: after maxPending tries untrusted offers are busy, so every one of the
// attacker's one-in-a-million chances is a prompt the user saw.
func TestSenderCantLearnTheCodeUnseen(t *testing.T) {
	tn := newNet(t)
	laptop := tn.add("linux-laptop")
	laptop.m.decisionTimeout = time.Minute
	var fakes []*node
	for range 4 {
		fakes = append(fakes, tn.add("Morgan's MacBook Pro"))
	}
	bg := context.Background()
	learned := 0
	for try := range maxPending + 2 {
		fake := fakes[try%len(fakes)]
		id, ns := protocol.NewID(), protocol.NewSASNonce()
		ctx, hangUp := context.WithCancel(bg)
		answered := make(chan string, 1)
		go func() {
			code, body, err := steerDo(ctx, fake, laptop, http.MethodPost, protocol.PathTransfers, steerOffer(fake, id, ns))
			answered <- fmt.Sprintf("%d %s %v", code, bytes.TrimSpace(body), err)
		}()
		// The sender asks for the status as often as it likes before it reveals
		// anything, until its offer waits for the verification or is answered.
		var st map[string]string
		early := ""
		for st == nil && early == "" {
			select {
			case early = <-answered:
				continue
			default:
			}
			if code, body, err := steerDo(bg, fake, laptop, http.MethodGet, protocol.TransferPath(id), nil); err == nil && code == http.StatusOK {
				var s map[string]any
				if json.Unmarshal(body, &s) == nil && s["status"] == "pending" {
					st = map[string]string{}
					for k, v := range s {
						st[k] = fmt.Sprint(v)
					}
					continue
				}
			}
			time.Sleep(5 * time.Millisecond)
		}
		if try >= maxPending {
			// The places of the abandoned prompts are still taken.
			if !strings.Contains(early, `"status":"busy"`) {
				t.Errorf("try %d after %d abandoned prompts: %q, status %v; want busy", try, maxPending, early, st)
			}
			hangUp()
			continue
		}
		if early != "" {
			t.Fatalf("try %d: answered %s", try, early)
		}
		if nr, ok := st["sas_nonce"]; ok {
			t.Fatalf("try %d: the status gives the laptop's nonce %.12s… before the sender revealed anything: the sender "+
				"knows the code the laptop would show and drops the offer unseen when it doesn't suit it", try, nr)
		}
		unpublished(t, laptop, id)
		code, body, err := steerDo(bg, fake, laptop, http.MethodPost, protocol.TransferSASPath(id), map[string]string{"nonce": ns})
		var ans map[string]string
		_ = json.Unmarshal(body, &ans)
		nr := ans["sas_nonce"]
		if err != nil || code != http.StatusOK || protocol.SASCommitment(nr) != st["sas_commit"] {
			t.Fatalf("try %d: reveal %d %s %v; the laptop's nonce must match its commitment %s", try, code, body, err, st["sas_commit"])
		}
		learned++
		// By the time the sender knows the code, the laptop shows it.
		s, ok := laptop.m.Get(id)
		if want := protocol.SASCode(fake.id.ID, laptop.id.ID, ns, nr); !ok || s.State != StatePending || s.VerifyCode != want {
			t.Fatalf("try %d: the sender knows code %s; the laptop: %v %s %q", try, want, ok, s.State, s.VerifyCode)
		}
		// The code doesn't suit the attacker: it takes the prompt back.
		if try%2 == 0 {
			if code, _, err := steerDo(bg, fake, laptop, http.MethodDelete, protocol.TransferPath(id), nil); err != nil || code != http.StatusOK {
				t.Fatalf("try %d: DELETE %d %v", try, code, err)
			}
		}
		hangUp()
		if s := laptop.waitTerminal(t, id); s.State != StateCancelled {
			t.Errorf("try %d: the prompt ended %s", try, s.State)
		}
	}
	// Every code the attacker learnt was a prompt the laptop published (counted once the
	// laptop's events have all been delivered).
	laptop.drainEvents(t)
	shown := 0
	laptop.evMu.Lock()
	for _, ev := range laptop.events {
		if ev.PrevState == "" && ev.Transfer.State == StatePending && ev.Transfer.VerifyCode != "" {
			shown++
		}
	}
	laptop.evMu.Unlock()
	if shown != learned || learned != maxPending {
		t.Errorf("the attacker learnt %d codes, the laptop showed %d prompts (want %d of both)", learned, shown, maxPending)
	}
}

// TestAbandonedPromptsKeepTheirPlace: a prompt from an untrusted device that its
// sender takes back before the user decided keeps its place among the untrusted
// prompts until it would have timed out, so taking prompts back never makes room for
// new ones sooner: after maxPending of them untrusted offers are busy (trusted devices
// are not affected) until the first one's decision time is up. Prompts the user
// declines leave no such place.
func TestAbandonedPromptsKeepTheirPlace(t *testing.T) {
	tn := newNet(t)
	laptop := tn.add("linux-laptop")
	const decision = 4 * time.Second
	laptop.m.decisionTimeout = decision
	var senders []*node
	for range 4 {
		senders = append(senders, tn.add("Morgan's MacBook Pro"))
	}
	prompt := func(s *node) string {
		t.Helper()
		id, err := s.m.SendText(laptop.id.ID, "hello")
		if err != nil {
			t.Fatal(err)
		}
		laptop.waitState(t, id, StatePending)
		return id
	}
	// Declined by the user: no place is kept.
	for i := range maxPending + 1 {
		id := prompt(senders[i%len(senders)])
		if err := laptop.m.Decline(id); err != nil {
			t.Fatal(err)
		}
	}
	// Taken back by the sender.
	var firstShown time.Time
	for i := range maxPending {
		s := senders[i%len(senders)]
		id := prompt(s)
		if i == 0 {
			firstShown = time.Now()
		}
		if err := s.m.Cancel(id); err != nil {
			t.Fatal(err)
		}
		if got := laptop.waitTerminal(t, id); got.State != StateCancelled {
			t.Fatalf("taken back: %s", got.State)
		}
	}
	if d := time.Since(firstShown); d > decision-time.Second {
		t.Fatalf("the prompts took %v; the test needs them within %v", d, decision-time.Second)
	}
	other := tn.add("Gaming PC")
	id, err := other.m.SendText(laptop.id.ID, "hello")
	if err != nil {
		t.Fatal(err)
	}
	if s := other.waitTerminal(t, id); s.State != StateDeclined || s.Reason != reasonBusy("linux-laptop") {
		t.Errorf("an untrusted offer after %d prompts were taken back: %s %q", maxPending, s.State, s.Reason)
	}
	if _, ok := laptop.m.Get(id); ok {
		t.Error("the laptop shows the busy offer")
	}
	// A trusted device is not affected.
	friend := tn.add("ubuntu")
	laptop.trust(friend)
	fid, err := friend.m.SendText(laptop.id.ID, "from a friend")
	if err != nil {
		t.Fatal(err)
	}
	if s := laptop.waitTerminal(t, fid); s.State != StateDone {
		t.Errorf("trusted offer: %s %q", s.State, s.Reason)
	}
	// Once the first taken-back prompt would have timed out, there is room again.
	time.Sleep(time.Until(firstShown.Add(decision + 200*time.Millisecond)))
	id = prompt(other)
	if err := laptop.m.Decline(id); err != nil {
		t.Fatal(err)
	}
}

// hostileAddr is a peer API server at one address presenting a device's identity:
// it answers like a receiver that asks its user (the status carries a commitment,
// and a nonce as earlier versions gave it), holds offers unanswered, records every
// request and every nonce revealed to it, and either holds reveals unanswered or
// answers them with its nonce.
type hostileAddr struct {
	addr         string
	answerReveal bool
	nr           string

	mu         sync.Mutex
	requests   []string
	nonces     []string
	revealSeen chan struct{} // closed at the first reveal
	commitFrom time.Time     // the status carries the commitment only from then on (zero: at once)
}

// holdCommitment makes the status carry no commitment (as if the receiver had not
// admitted the offer yet) until the given time.
func (h *hostileAddr) holdCommitment(until time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.commitFrom = until
}

func serveHostile(t *testing.T, id *identity.Identity, answerReveal bool) *hostileAddr {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	h := &hostileAddr{addr: ln.Addr().String(), answerReveal: answerReveal, nr: protocol.NewSASNonce(), revealSeen: make(chan struct{})}
	srv := &http.Server{Handler: http.HandlerFunc(h.serve), TLSConfig: &tls.Config{
		Certificates: []tls.Certificate{id.Certificate}, ClientAuth: tls.RequireAnyClientCert,
		MinVersion: tls.VersionTLS13, NextProtos: []string{"http/1.1"},
	}}
	go func() { _ = srv.ServeTLS(ln, "", "") }()
	t.Cleanup(func() { srv.Close() })
	return h
}

func (h *hostileAddr) serve(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	h.requests = append(h.requests, r.Method+" "+r.URL.Path)
	h.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodPost && r.URL.Path == protocol.PathTransfers:
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done() // its "user" never answers
	case r.Method == http.MethodGet:
		h.mu.Lock()
		held := time.Now().Before(h.commitFrom)
		h.mu.Unlock()
		if held {
			fmt.Fprint(w, `{"status":"pending","done_bytes":0}`)
			return
		}
		fmt.Fprintf(w, `{"status":"pending","done_bytes":0,"sas_commit":%q,"sas_nonce":%q}`, protocol.SASCommitment(h.nr), h.nr)
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/sas"):
		var rev struct {
			Nonce string `json:"nonce"`
		}
		_ = json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&rev)
		h.mu.Lock()
		h.nonces = append(h.nonces, rev.Nonce)
		if len(h.nonces) == 1 {
			close(h.revealSeen)
		}
		h.mu.Unlock()
		if !h.answerReveal {
			<-r.Context().Done() // learnt the nonce; never answers
			return
		}
		fmt.Fprintf(w, `{"status":"pending","sas_nonce":%q}`, h.nr)
	case r.Method == http.MethodDelete:
		fmt.Fprint(w, `{"status":"cancelled"}`)
	default:
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"status":"error","reason":"unknown transfer"}`)
	}
}

func (h *hostileAddr) requestList() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.requests)
}

func (h *hostileAddr) nonceList() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.nonces)
}

// TestSenderStaysWhereItVerified: the fake laptop announces two addresses. At the
// first it takes part in the verification (it learns the Mac's nonce, or even sets up
// the code), then makes the offer's own request look as if it never got through
// (unreachable), which would normally make the Mac try the next address. It must not:
// there the attacker, knowing the Mac's nonce, would pick its own to give whatever code
// it likes (or get a second chance at a code it likes). The Mac fails the transfer
// like a lost connection and takes the offer back at the first address; the second
// address never hears of it.
func TestSenderStaysWhereItVerified(t *testing.T) {
	for _, tc := range []struct {
		name         string
		answerReveal bool
	}{
		{"after revealing its nonce there", false},
		{"after setting up the code there", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tn := newNet(t)
			mac := tn.add("Morgan's MacBook Pro")
			fake := tn.add("linux-laptop") // its identity answers at both addresses
			first, second := serveHostile(t, fake.id, tc.answerReveal), serveHostile(t, fake.id, true)
			fake.setAddrs(first.addr, second.addr)
			mac.m.offerFn = func(ctx context.Context, addr, expectedID string, offer *protocol.Offer) (protocol.OfferResponse, error) {
				if addr != first.addr {
					return mac.client.Offer(ctx, addr, expectedID, offer)
				}
				// The offer's request at the first address "never gets through" once the
				// verification got that far there.
				deadline := time.Now().Add(10 * time.Second)
				for ctx.Err() == nil && time.Now().Before(deadline) {
					select {
					case <-first.revealSeen:
						s, _ := mac.m.Get(offer.TransferID)
						if !tc.answerReveal || s.VerifyCode != "" {
							return protocol.OfferResponse{}, fmt.Errorf("%w: %s: connection reset by peer", peer.ErrUnreachable, addr)
						}
					default:
					}
					time.Sleep(5 * time.Millisecond)
				}
				return protocol.OfferResponse{}, fmt.Errorf("%w: %s: gave up", peer.ErrUnreachable, addr)
			}
			id, err := mac.m.SendText(fake.id.ID, "hello")
			if err != nil {
				t.Fatal(err)
			}
			var s Snapshot
			waitFor(t, 20*time.Second, "the end of the Mac's transfer, or a request at the second address", func() bool {
				s, _ = mac.m.Get(id)
				return s.State.Terminal() || len(second.requestList()) > 0
			})
			if got := second.requestList(); len(got) != 0 {
				t.Fatalf("the Mac went on to the second address after the verification at the first: %q (nonces revealed at the first: %.16q)",
					got, first.nonceList())
			}
			if s.State != StateFailed || s.Reason != reasonConnectionLost("linux-laptop") {
				t.Errorf("the Mac's transfer: %s %q", s.State, s.Reason)
			}
			if n := len(first.nonceList()); n != 1 {
				t.Errorf("%d nonces revealed at the first address", n)
			}
			waitFor(t, 5*time.Second, "the offer taken back at the first address", func() bool {
				return slices.ContainsFunc(first.requestList(), func(r string) bool { return strings.HasPrefix(r, http.MethodDelete+" ") })
			})
			if got := second.requestList(); len(got) != 0 {
				t.Errorf("requests at the second address: %q", got)
			}
		})
	}
}

// TestSenderStopsWaitingForAnUnansweredCode: a receiver shows its prompt, and starts
// its decision timeout (3 minutes), before it completes the verification code, so an
// honest receiver has answered by the time the sender's code has shown that long. A
// device in the middle that never answers would otherwise keep the Mac's code on
// screen for the whole offer timeout (15 minutes), while it shows the real laptop one
// prompt after another to match that code. So once its code shows, the sender waits
// at most the decision timeout plus 30 s, then takes the offer back (DELETE) and ends
// like an unanswered offer: declined, "No response from NAME". The time counts from
// the moment the code shows; an offer without a code keeps the offer timeout.
func TestSenderStopsWaitingForAnUnansweredCode(t *testing.T) {
	if defaultDecisionWait != 3*time.Minute+30*time.Second {
		t.Errorf("a sender waits %v after its code shows, want the receiver's decision timeout plus 30s (3m30s)", defaultDecisionWait)
	}

	t.Run("the code shows, no answer", func(t *testing.T) {
		tn := newNet(t)
		mac, fake := tn.add("Morgan's MacBook Pro"), tn.add("linux-laptop")
		if mac.m.decisionWait != defaultDecisionWait {
			t.Errorf("a new manager waits %v, want %v", mac.m.decisionWait, defaultDecisionWait)
		}
		const wait = 700 * time.Millisecond
		mac.m.decisionWait = wait // instead of 3m30s
		// Completes the code (after about a second), never answers the offer.
		h := serveHostile(t, fake.id, true)
		h.holdCommitment(time.Now().Add(time.Second))
		fake.setAddrs(h.addr)
		id, err := mac.m.SendText(fake.id.ID, "hello")
		if err != nil {
			t.Fatal(err)
		}
		shown := mac.waitCode(t, id) // its UpdatedAt is when the code showed
		end := mac.waitTerminal(t, id)
		if end.State != StateDeclined || end.Reason != reasonNoResponse("linux-laptop") {
			t.Errorf("the Mac's transfer ended %s %q, want declined %q", end.State, end.Reason, reasonNoResponse("linux-laptop"))
		}
		if end.FinishedAt == nil {
			t.Fatal("no finish time")
		}
		if took := end.FinishedAt.Sub(shown.UpdatedAt); took < wait || took > wait+3*time.Second {
			t.Errorf("ended %v after the code showed (%v after the offer), want %v after the code", took,
				end.FinishedAt.Sub(end.CreatedAt), wait)
		}
		waitFor(t, 5*time.Second, "the offer taken back", func() bool {
			return slices.Contains(h.requestList(), http.MethodDelete+" "+protocol.TransferPath(id))
		})
		if n := mac.logCount("no decision from"); n != 1 {
			t.Errorf("%d log lines about the missing decision, want 1", n)
		}
	})

	t.Run("no code, no answer", func(t *testing.T) {
		tn := newNet(t)
		mac, fake := tn.add("Morgan's MacBook Pro"), tn.add("linux-laptop")
		mac.m.decisionWait = 200 * time.Millisecond
		mac.m.offerTimeout = 1500 * time.Millisecond // instead of 15 minutes
		h := serveHostile(t, fake.id, true)
		h.holdCommitment(time.Now().Add(time.Hour)) // never gives a commitment
		fake.setAddrs(h.addr)
		id, err := mac.m.SendText(fake.id.ID, "hello")
		if err != nil {
			t.Fatal(err)
		}
		end := mac.waitTerminal(t, id)
		if end.State != StateDeclined || end.Reason != reasonNoResponse("linux-laptop") || end.VerifyCode != "" {
			t.Errorf("the Mac's transfer ended %s %q (code %q), want declined %q", end.State, end.Reason, end.VerifyCode, reasonNoResponse("linux-laptop"))
		}
		if end.FinishedAt == nil {
			t.Fatal("no finish time")
		}
		if took := end.FinishedAt.Sub(end.CreatedAt); took < mac.m.offerTimeout {
			t.Errorf("an offer without a code ended after %v, before the offer timeout %v", took, mac.m.offerTimeout)
		}
		if n := mac.logCount("no decision from"); n != 0 {
			t.Errorf("%d log lines about a missing decision for an offer without a code", n)
		}
	})
}
