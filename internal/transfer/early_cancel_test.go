package transfer

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"testing"
	"time"

	"chimeralink/internal/protocol"
)

// rawDo sends a request with an optional JSON body to another node's peer API as
// node from, with from's client certificate, and returns the status code and body.
// It may be called from any goroutine.
func rawDo(from, to *node, method, path string, body any) (int, []byte, error) {
	var rd io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rd = bytes.NewReader(data)
	}
	c := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		TLSClientConfig:   &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{from.id.Certificate}},
		DisableKeepAlives: true,
	}}
	req, err := http.NewRequest(method, "https://127.0.0.1:"+strconv.Itoa(to.port)+path, rd)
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

// A DELETE for an unknown transfer ID refuses a later offer of that
// ID only from the same sender, never one from another device, and a flood of such
// DELETEs stays bounded.
func TestEarlyCancelIsPerSender(t *testing.T) {
	tn := newNet(t)
	a, b, evil := tn.add("Alpha"), tn.add("Bravo"), tn.add("Evil")
	victimID := protocol.NewID()
	if code, body, err := rawDo(evil, b, http.MethodDelete, protocol.TransferPath(victimID), nil); err != nil || code != http.StatusNotFound {
		t.Errorf("another device's DELETE of an unknown ID: %d %s %v", code, bytes.TrimSpace(body), err)
	}
	// The real sender now offers that ID: it is shown.
	off := protocol.Offer{TransferID: victimID, Sender: a.info(), Kind: protocol.KindText, Text: "hi"}
	done := make(chan error, 1)
	go func() {
		_, _, err := rawDo(a, b, http.MethodPost, protocol.PathTransfers, off)
		done <- err
	}()
	stop := make(chan struct{})
	defer close(stop)
	go revealOver(a.client, "127.0.0.1:"+strconv.Itoa(b.port), b.id.ID, a.id.ID, victimID, stop)
	b.waitState(t, victimID, StatePending)
	if err := b.m.Decline(victimID); err != nil {
		t.Error(err)
	}
	if err := <-done; err != nil {
		t.Error(err)
	}

	// The same sender: DELETE first, then the offer → refused as cancelled.
	own := protocol.NewID()
	if _, _, err := rawDo(a, b, http.MethodDelete, protocol.TransferPath(own), nil); err != nil {
		t.Fatal(err)
	}
	off2 := protocol.Offer{TransferID: own, Sender: a.info(), Kind: protocol.KindText, Text: "hi"}
	code, body, err := rawDo(a, b, http.MethodPost, protocol.PathTransfers, off2)
	var resp protocol.OfferResponse
	if err != nil || json.Unmarshal(body, &resp) != nil || code != http.StatusOK || resp.Status != protocol.StatusCancelled {
		t.Errorf("own offer after own DELETE: %d %s %v", code, bytes.TrimSpace(body), err)
	}
	if _, ok := b.m.Get(own); ok {
		t.Errorf("offer cancelled in advance was recorded")
	}

	// A flood of DELETEs stays bounded (most of it straight to the manager, so the
	// test does not use up the system's ephemeral ports).
	for i := range maxEarlyCancels + 100 {
		if i < 20 {
			if _, _, err := rawDo(evil, b, http.MethodDelete, protocol.TransferPath(protocol.NewID()), nil); err != nil {
				t.Fatal(err)
			}
			continue
		}
		b.m.HandleCancel(evil.id.ID, protocol.NewID())
	}
	b.m.mu.Lock()
	n := len(b.m.early)
	b.m.mu.Unlock()
	if n > maxEarlyCancels {
		t.Errorf("%d early cancellations remembered", n)
	}
}
