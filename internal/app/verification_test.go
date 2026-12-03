package app

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"chimeralink/internal/protocol"
	"chimeralink/internal/transfer"
)

// TestVerifyingOfferIsInvisible: an offer that waits for its sender's verification
// nonce reaches no window, desktop companion, notification, shell line, printed
// request or command (the local API neither lists it nor lets anyone accept it). Only
// once the sender revealed its nonce does it show as a request, carrying the code
// both devices show; the receiver's nonce goes back to the sender only with it.
func TestVerifyingOfferIsInvisible(t *testing.T) {
	for _, mode := range []Mode{ModeShell, ModeHeadless} {
		var mgr *transfer.Manager
		e := newTestEnvWith(t, mode, func(a *App) transferAPI {
			mgr = transfer.NewManager(transfer.Options{Policy: a.store.Policy(), Self: a.selfInfo, OnEvent: a.onTransferEvent, Logf: a.logf})
			return mgr
		})
		ui := e.openEvents(t.Context())
		ui.nextNamed(t, "hello")
		desk := e.openDesktopEvents(t.Context())
		desk.nextNamed(t, "hello")

		offer := &protocol.Offer{TransferID: protocol.NewID(), Kind: protocol.KindText, Text: "the wifi password",
			Sender: protocol.DeviceInfo{ID: testPeerID, Name: "Gaming PC", Platform: protocol.PlatformWindows}}
		ctx, cancel := context.WithCancel(t.Context())
		answered := make(chan protocol.OfferResponse, 1)
		go func() {
			_, r := mgr.HandleOffer(ctx, testPeerID, "192.0.2.5:40000", offer)
			answered <- r
		}()
		var commit string
		eventually(t, "the receiver's verification commitment", func() bool {
			st, ok := mgr.HandleStatus(testPeerID, offer.TransferID)
			commit = st.SASCommit
			return ok && commit != "" && st.SASNonce == ""
		})
		time.Sleep(200 * time.Millisecond) // anything published would be on its way by now

		var st State
		e.call("GET", "/api/local/state", nil, 200, &st)
		if len(st.Transfers) != 0 || mgr.PendingCount() != 0 {
			t.Errorf("%s: state lists %d transfers, %d prompts", mode, len(st.Transfers), mgr.PendingCount())
		}
		for _, action := range []string{"accept", "decline", "cancel"} {
			if code, body, _ := e.request("POST", "/api/local/transfers/"+offer.TransferID+"/"+action, map[string]bool{"trust": true}); code != http.StatusNotFound {
				t.Errorf("%s: %s while verifying: %d %s", mode, action, code, body)
			}
		}
		if out := e.out.String(); strings.Contains(out, `"type":"notify"`) || strings.Contains(out, "wants to send") || strings.Contains(out, "notification:") {
			t.Errorf("%s: output while verifying: %q", mode, out)
		}

		// The sender reveals its nonce: now it is a request with its code, and the sender
		// gets the receiver's nonce.
		nonce := protocol.NewSASNonce()
		theirs, code, reason := mgr.HandleSAS(testPeerID, offer.TransferID, nonce)
		if code != http.StatusOK || protocol.SASCommitment(theirs) != commit {
			t.Fatalf("%s: reveal: %d %s; the receiver's nonce %q must match its commitment", mode, code, reason, theirs)
		}
		want := protocol.SASCode(testPeerID, testSelfID, nonce, theirs)
		var first transfer.Snapshot
		if d := ui.nextNamed(t, "transfer"); json.Unmarshal([]byte(d), &first) != nil ||
			first.ID != offer.TransferID || first.State != transfer.StatePending || first.VerifyCode != want || first.Text != "" {
			t.Errorf("%s: first transfer event %s, want the prompt with code %s", mode, d, want)
		}
		if d := ui.nextNamed(t, "attention"); !strings.Contains(d, `"reason":"request"`) {
			t.Errorf("%s: attention %s", mode, d)
		}
		if d, _ := desk.collect(t, "notify"); !strings.Contains(d, `"category":"request"`) {
			t.Errorf("%s: desktop notify %s", mode, d)
		}
		switch mode {
		case ModeShell:
			eventually(t, "the shell's request notification", func() bool { return strings.Contains(e.out.String(), `"category":"request"`) })
		case ModeHeadless:
			eventually(t, "the printed request", func() bool { return strings.Contains(e.out.String(), "Verification code: "+want) })
		}
		e.call("GET", "/api/local/state", nil, 200, &st)
		if len(st.Transfers) != 1 || st.Transfers[0].VerifyCode != want {
			t.Errorf("%s: state after the reveal: %+v", mode, st.Transfers)
		}
		e.call("POST", "/api/local/transfers/"+offer.TransferID+"/decline", nil, 200, nil)
		select {
		case r := <-answered:
			if r.Status != protocol.StatusDeclined {
				t.Errorf("%s: answer %+v", mode, r)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: the offer was not answered", mode)
		}
		cancel()
	}
}
