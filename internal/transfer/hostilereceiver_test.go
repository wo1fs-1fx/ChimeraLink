package transfer

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"chimeralink/internal/protocol"
)

// Attacks by a device that answers for the laptop when the user sends from the Mac.

// trickRecv is a hostile receiver's peer API (the fake laptop's) that answers the
// verification in one of several ways, and records what the sender asked.
type trickRecv struct {
	mode string

	mu         sync.Mutex
	requests   []string
	nonces     []string // nonces revealed to it
	statusN    int
	nrs        []string // nonces it committed to, in order
	revealSeen chan struct{}
	revealOnce sync.Once
	offerW     chan string // what to answer the offer with (after the reveal)
}

func newTrickRecv(mode string) *trickRecv {
	return &trickRecv{mode: mode, revealSeen: make(chan struct{}), offerW: make(chan string, 1)}
}

func (h *trickRecv) commitFor(i int) (string, string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for len(h.nrs) <= i {
		h.nrs = append(h.nrs, protocol.NewSASNonce())
	}
	return h.nrs[i], protocol.SASCommitment(h.nrs[i])
}

func (h *trickRecv) serve(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	h.requests = append(h.requests, r.Method+" "+r.URL.Path)
	revealed := len(h.nonces) > 0
	h.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodPost && r.URL.Path == protocol.PathTransfers:
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case ans := <-h.offerW:
			if s, ok := strings.CutPrefix(ans, "409 "); ok {
				w.WriteHeader(http.StatusConflict)
				ans = s
			}
			fmt.Fprint(w, ans)
		case <-r.Context().Done():
		}
	case r.Method == http.MethodGet:
		h.mu.Lock()
		h.statusN++
		n := h.statusN
		h.mu.Unlock()
		idx := 0
		switch h.mode {
		case "alternating-commit":
			idx = n - 1 // a new commitment at every poll
		case "409-then-other-commit":
			if revealed {
				idx = 1
			}
		}
		nr, c := h.commitFor(idx)
		if revealed && h.mode == "409-then-other-commit" {
			fmt.Fprintf(w, `{"status":"pending","done_bytes":0,"sas_commit":%q,"sas_nonce":%q}`, c, nr)
			return
		}
		fmt.Fprintf(w, `{"status":"pending","done_bytes":0,"sas_commit":%q}`, c)
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/sas"):
		var rev protocol.SASReveal
		_ = json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&rev)
		h.mu.Lock()
		h.nonces = append(h.nonces, rev.Nonce)
		h.mu.Unlock()
		h.revealOnce.Do(func() { close(h.revealSeen) })
		switch h.mode {
		case "409-then-other-commit":
			w.WriteHeader(http.StatusConflict)
			fmt.Fprint(w, `{"status":"error","reason":"the transfer is not waiting for a verification nonce"}`)
		case "reveal-400-incomplete":
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"status":"error","reason":"incomplete request"}`)
		case "reveal-404":
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"status":"error","reason":"unknown transfer"}`)
		case "reveal-wrong-nonce":
			fmt.Fprintf(w, `{"status":"pending","sas_nonce":%q}`, protocol.NewSASNonce())
		case "alternating-commit":
			// Answer with the nonce of the latest commitment.
			h.mu.Lock()
			nr := h.nrs[len(h.nrs)-1]
			h.mu.Unlock()
			fmt.Fprintf(w, `{"status":"pending","sas_nonce":%q}`, nr)
		case "busy-after-reveal":
			h.offerW <- `{"status":"busy"}`
			<-r.Context().Done()
		case "declined-verify-failed-after-reveal":
			h.offerW <- `{"status":"declined","reason":"The verification failed."}`
			<-r.Context().Done()
		case "dup-after-reveal":
			h.offerW <- `409 {"status":"error","reason":"duplicate transfer ID"}`
			<-r.Context().Done()
		case "hijack-reset":
			resetConn(w)
		}
	case r.Method == http.MethodDelete:
		fmt.Fprint(w, `{"status":"cancelled"}`)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// TestHostileReceiverGetsOneNonce: a hostile receiver tries to get more than one nonce
// out of one send from the Mac, which would give it a second chance at a code it
// likes, or to make the Mac go on to another address after it saw the nonce. Whatever
// it answers, it gets one nonce: a reveal that it claims didn't arrive (its connection
// reset, or "incomplete request") is sent again with that same nonce to the same
// address while its status still shows the same commitment, and every other failure
// ends the verification after one reveal. The Mac makes one offer, shows no code (but
// for the one honest-looking exchange) and never contacts the second address except to
// take the offer back.
func TestHostileReceiverGetsOneNonce(t *testing.T) {
	resent := map[string]bool{"reveal-400-incomplete": true, "hijack-reset": true}
	for _, mode := range []string{"409-then-other-commit", "alternating-commit", "reveal-400-incomplete", "reveal-404",
		"reveal-wrong-nonce", "busy-after-reveal", "declined-verify-failed-after-reveal", "dup-after-reveal", "hijack-reset"} {
		t.Run(mode, func(t *testing.T) {
			tn := newNet(t)
			mac := tn.add("Morgan's MacBook Pro")
			mac.m.verifyTimeout = 1500 * time.Millisecond // how long the Mac tries to reveal its nonce
			fake := tn.add("linux-laptop")
			h, second := newTrickRecv(mode), newTrickRecv("none")
			fake.setAddrs(serveTLSWith(t, fake.id, http.HandlerFunc(h.serve)), serveTLSWith(t, fake.id, http.HandlerFunc(second.serve)))
			id, err := mac.m.SendText(fake.id.ID, "hello")
			if err != nil {
				t.Fatal(err)
			}
			var s Snapshot
			if mode == "alternating-commit" {
				// Its first status already carries a commitment, and the nonce it answers
				// with opens it: the Mac shows a code and waits, having asked once.
				s = mac.waitCode(t, id)
				h.mu.Lock()
				polls, nr0, ns := h.statusN, h.nrs[0], h.nonces[0]
				h.mu.Unlock()
				if want := protocol.SASCode(mac.id.ID, fake.id.ID, ns, nr0); s.VerifyCode != want || polls != 1 {
					t.Errorf("code %q (want %q), %d status requests", s.VerifyCode, want, polls)
				}
				time.Sleep(1500 * time.Millisecond) // does it ask for the commitment again?
				h.mu.Lock()
				polls = h.statusN
				h.mu.Unlock()
				if polls != 1 {
					t.Errorf("the Mac asked for the status %d times after its code was set up", polls)
				}
				_ = mac.m.Cancel(id)
				s = mac.waitTerminal(t, id)
				s.VerifyCode = ""
			} else {
				s = mac.waitTerminal(t, id)
			}
			time.Sleep(300 * time.Millisecond)
			h.mu.Lock()
			nonces := slices.Clone(h.nonces)
			reqs := slices.Clone(h.requests)
			h.mu.Unlock()
			second.mu.Lock()
			reqs2 := slices.Clone(second.requests)
			second.mu.Unlock()
			distinct := slices.Compact(slices.Sorted(slices.Values(nonces)))
			t.Logf("Mac: %s %q code %q; %d reveals (%d distinct nonces); requests at the first address: %d, at the second: %q",
				s.State, s.Reason, s.VerifyCode, len(nonces), len(distinct), len(reqs), reqs2)
			if len(distinct) != 1 {
				t.Errorf("the hostile receiver got %d different nonces from one send", len(distinct))
			}
			if resent[mode] != (len(nonces) > 1) {
				t.Errorf("%d reveals; sent again: %v, want %v", len(nonces), len(nonces) > 1, resent[mode])
			}
			if slices.ContainsFunc(reqs2, func(r string) bool { return !strings.HasPrefix(r, http.MethodDelete) }) {
				t.Errorf("the Mac went on to the second address: %q", reqs2)
			}
			if s.VerifyCode != "" {
				t.Errorf("the Mac shows a code: %q", s.VerifyCode)
			}
			if resent[mode] && s.Reason != "Couldn't set up the verification code with linux-laptop." {
				t.Errorf("Mac: %s %q", s.State, s.Reason)
			}
			offers := 0
			for _, r := range reqs {
				if r == http.MethodPost+" "+protocol.PathTransfers {
					offers++
				}
			}
			if offers != 1 {
				t.Errorf("%d offers at the first address", offers)
			}
		})
	}
}

// relayServer is a device in the middle that answers for the laptop (with its own
// key) and relays to the real laptop as the Mac (fakeMac): it hands the Mac the
// laptop's commitment, the Mac's nonce to the laptop and the laptop's nonce back, so
// that both devices use the very same pair of nonces.
type relayServer struct {
	fakeMac  *node // offers to the real laptop
	laptop   *node
	mu       sync.Mutex
	relayID  string // the fake Mac's transfer on the laptop
	commit   string // the laptop's commitment, handed to the Mac as the fake laptop's
	ns, nr   string
	started  bool
	answered chan string
}

func (rs *relayServer) startRelay() {
	rs.mu.Lock()
	if rs.started {
		rs.mu.Unlock()
		return
	}
	rs.started = true
	rs.relayID = protocol.NewID()
	id := rs.relayID
	rs.mu.Unlock()
	go func() {
		code, body, err := steerDo(context.Background(), rs.fakeMac, rs.laptop, http.MethodPost, protocol.PathTransfers,
			map[string]any{"transfer_id": id, "sender": rs.fakeMac.info(), "kind": "text", "text": "hello", "total_size": 5})
		rs.answered <- fmt.Sprintf("%d %s %v", code, strings.TrimSpace(string(body)), err)
	}()
	go func() {
		for range 2000 {
			st, err := rs.fakeMac.client.Status(context.Background(), rs.laptop.addr(), rs.laptop.id.ID, id)
			if err == nil && st.SASCommit != "" {
				rs.mu.Lock()
				rs.commit = st.SASCommit
				rs.mu.Unlock()
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
}

func (rs *relayServer) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodPost && r.URL.Path == protocol.PathTransfers:
		_, _ = io.Copy(io.Discard, r.Body)
		rs.startRelay()
		<-r.Context().Done()
	case r.Method == http.MethodGet:
		rs.mu.Lock()
		c := rs.commit
		rs.mu.Unlock()
		if c == "" {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"status":"error","reason":"unknown transfer"}`)
			return
		}
		fmt.Fprintf(w, `{"status":"pending","done_bytes":0,"sas_commit":%q}`, c)
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/sas"):
		var rev protocol.SASReveal
		_ = json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&rev)
		rs.mu.Lock()
		id := rs.relayID
		rs.ns = rev.Nonce
		rs.mu.Unlock()
		// The Mac's nonce goes to the laptop as the fake Mac's.
		nr, err := rs.fakeMac.client.RevealSAS(context.Background(), rs.laptop.addr(), rs.laptop.id.ID, id, rev.Nonce)
		if err != nil {
			w.WriteHeader(http.StatusConflict)
			fmt.Fprintf(w, `{"status":"error","reason":%q}`, err.Error())
			return
		}
		rs.mu.Lock()
		rs.nr = nr
		rs.mu.Unlock()
		fmt.Fprintf(w, `{"status":"pending","sas_nonce":%q}`, nr)
	case r.Method == http.MethodDelete:
		fmt.Fprint(w, `{"status":"cancelled"}`)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// TestRelayedNoncesStillGiveDifferentCodes: a device in the middle relays the real
// laptop's commitment to the Mac, the Mac's nonce to the laptop and the laptop's nonce
// back. The relay works at the protocol level (the Mac accepts the laptop's
// commitment and nonce as the fake laptop's), and both devices use the same nonces,
// but the two screens show different codes: both device IDs go into the code.
func TestRelayedNoncesStillGiveDifferentCodes(t *testing.T) {
	for round := range 5 {
		t.Run(fmt.Sprint(round), func(t *testing.T) {
			tn := newNet(t)
			mac := tn.add("Morgan's MacBook Pro")
			laptop := tn.add("linux-laptop")
			fakeLaptop := tn.add("linux-laptop")      // the Mac sends to this identity
			fakeMac := tn.add("Morgan's MacBook Pro") // offers to the real laptop
			rs := &relayServer{fakeMac: fakeMac, laptop: laptop, answered: make(chan string, 1)}
			fakeLaptop.setAddrs(serveTLSWith(t, fakeLaptop.id, http.HandlerFunc(rs.serve)))

			out, err := mac.m.SendText(fakeLaptop.id.ID, "hello")
			if err != nil {
				t.Fatal(err)
			}
			macShows := mac.waitCode(t, out).VerifyCode
			rs.mu.Lock()
			relayID, ns, nr, commit := rs.relayID, rs.ns, rs.nr, rs.commit
			rs.mu.Unlock()
			s := laptop.waitState(t, relayID, StatePending)
			if protocol.SASCommitment(nr) != commit || ns == "" {
				t.Fatalf("relay incomplete: ns %q nr %q", ns, nr)
			}
			wantMac := protocol.SASCode(mac.id.ID, fakeLaptop.id.ID, ns, nr)
			wantLaptop := protocol.SASCode(fakeMac.id.ID, laptop.id.ID, ns, nr)
			t.Logf("same nonces on both sides; the Mac shows %s, the laptop's prompt %s", macShows, s.VerifyCode)
			if macShows != wantMac || s.VerifyCode != wantLaptop {
				t.Errorf("codes %s/%s, want %s/%s", macShows, s.VerifyCode, wantMac, wantLaptop)
			}
			if macShows == s.VerifyCode {
				t.Errorf("relayed nonces give the same code on both screens: %s", macShows)
			}
			_ = laptop.m.Decline(relayID)
			_ = mac.m.Cancel(out)
		})
	}
}
