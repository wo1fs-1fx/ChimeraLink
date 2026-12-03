package peer

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"chimeralink/internal/protocol"
)

// TestRevealSAS: POST /api/v1/transfers/{id}/sas hands the authenticated sender, the
// transfer ID and the body's nonce to the SASHandler, a malformed body as nonce "";
// the answer is {"status":"pending","sas_nonce":…} with the handler's nonce, or the
// handler's code with its reason, and Client.RevealSAS maps it.
func TestRevealSAS(t *testing.T) {
	e := newEnv(t)
	type call struct{ sender, id, nonce string }
	var mu sync.Mutex
	var calls []call
	theirs := protocol.NewSASNonce()
	record := func(senderID, id, nonce string) {
		mu.Lock()
		calls = append(calls, call{senderID, id, nonce})
		mu.Unlock()
	}
	e.h.sas = func(senderID, id, nonce string) (string, int, string) {
		record(senderID, id, nonce)
		switch nonce {
		case "taken":
			return "", http.StatusConflict, "the transfer is not waiting for a verification nonce"
		case "":
			return "", http.StatusBadRequest, "the verification failed"
		case "silent":
			return "", http.StatusOK, "" // a 200 without a nonce
		}
		return theirs, http.StatusOK, ""
	}
	last := func() call {
		mu.Lock()
		defer mu.Unlock()
		if len(calls) == 0 {
			return call{}
		}
		return calls[len(calls)-1]
	}
	ctx := context.Background()
	id := protocol.NewID()
	nonce := protocol.NewSASNonce()
	if got, err := e.c.RevealSAS(ctx, e.addr, e.server.ID, id, nonce); err != nil || got != theirs {
		t.Fatalf("RevealSAS: %q %v, want the handler's nonce", got, err)
	}
	if got := last(); got != (call{e.client.ID, id, nonce}) {
		t.Errorf("handler got %+v", got)
	}
	if got, err := e.c.RevealSAS(ctx, e.addr, e.server.ID, id, "taken"); got != "" || err == nil || !strings.Contains(err.Error(), "HTTP 409") {
		t.Errorf("409: %q %v", got, err)
	}
	if got, err := e.c.RevealSAS(ctx, e.addr, e.server.ID, id, "silent"); got != "" || err == nil {
		t.Errorf("an answer without the receiver's nonce: %q %v", got, err)
	}
	e.h.sas = nil
	if _, err := e.c.RevealSAS(ctx, e.addr, e.server.ID, id, nonce); !errors.Is(err, errTransferUnknown) {
		t.Errorf("404: %v", err)
	}
	if _, err := e.c.RevealSAS(ctx, e.addr, e.server.ID, "not-an-id", nonce); err == nil {
		t.Error("an invalid transfer ID was sent")
	}
	if _, err := e.c.RevealSAS(ctx, e.addr, e.client.ID, id, nonce); !errors.Is(err, ErrIdentityMismatch) {
		t.Errorf("wrong pin: %v", err)
	}

	// Raw bodies: the answer's shape, and malformed bodies reach the handler as "".
	e.h.sas = func(senderID, id, nonce string) (string, int, string) {
		record(senderID, id, nonce)
		if nonce == "" {
			return "", http.StatusBadRequest, "the verification failed"
		}
		return theirs, http.StatusOK, ""
	}
	c := rawClient(e.client)
	for _, tc := range []struct {
		body, nonce string
		code        int
		answer      string
	}{
		{`{"nonce":"abc"}`, "abc", 200, `{"status":"pending","sas_nonce":"` + theirs + `"}`},
		{` {"Nonce":"abc","other":[1]} `, "abc", 200, `{"status":"pending","sas_nonce":"` + theirs + `"}`},
		{`{"nonce":"abc"} {"nonce":"def"}`, "", 400, `{"reason":"the verification failed","status":"error"}`},
		{`["abc"]`, "", 400, ""},
		{`{"nonce":1}`, "", 400, ""},
		{`not json`, "", 400, ""},
		{``, "", 400, ""},
		{`{"nonce":"` + strings.Repeat("a", protocol.MaxSASRevealBytes) + `"}`, "", 400, ""},
	} {
		resp, err := c.Post("https://"+e.addr+protocol.TransferSASPath(id), "application/json", strings.NewReader(tc.body))
		if err != nil {
			t.Fatalf("%.40q: %v", tc.body, err)
		}
		data, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != tc.code || last().nonce != tc.nonce || last().sender != e.client.ID {
			t.Errorf("%.40q: HTTP %d, handler %+v", tc.body, resp.StatusCode, last())
		}
		if tc.answer != "" && strings.TrimSpace(string(data)) != tc.answer {
			t.Errorf("%.40q: answer %s", tc.body, data)
		}
		var v map[string]string
		if json.Unmarshal(data, &v) != nil || resp.Header.Get("Cache-Control") != "no-store" {
			t.Errorf("%.40q: answer %s, headers %v", tc.body, data, resp.Header)
		}
	}
}

// TestRevealSASCutShort: a reveal whose body ends before its Content-Length (the
// connection broke while it was sent) never reaches the handler: it was not
// delivered, and the sender may send it again.
func TestRevealSASCutShort(t *testing.T) {
	e := newEnv(t)
	var mu sync.Mutex
	called := 0
	e.h.sas = func(string, string, string) (string, int, string) {
		mu.Lock()
		called++
		mu.Unlock()
		return protocol.NewSASNonce(), http.StatusOK, ""
	}
	c := dialRaw(t, e.addr, e.client)
	fmt.Fprintf(c, "POST %s HTTP/1.1\r\nHost: peer\r\nContent-Type: application/json\r\nContent-Length: 80\r\n\r\n{\"nonce\":\"ab",
		protocol.TransferSASPath(protocol.NewID()))
	if err := c.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	resp, answer := readOfferAnswer(t, c, bufio.NewReader(c), 10*time.Second)
	if resp.StatusCode != http.StatusBadRequest || answer.Reason != "incomplete request" {
		t.Errorf("answer HTTP %d %+v", resp.StatusCode, answer)
	}
	mu.Lock()
	defer mu.Unlock()
	if called != 0 {
		t.Errorf("the handler got a reveal that was cut short (%d calls)", called)
	}
}

// TestRevealSASIncompleteAnswer: Client.RevealSAS reports the answer to a reveal that
// the receiver couldn't read to its end (400 "incomplete request", which its handler
// never saw) as ErrIncompleteRequest, so that the sender sends it again. Any other 400
// is a plain error, and a 400 whose answer is cut short a lost connection (whether the
// receiver took the nonce is unknown then).
func TestRevealSASIncompleteAnswer(t *testing.T) {
	e := newEnv(t)
	e.h.sas = func(_, _, nonce string) (string, int, string) {
		if nonce == "cut short" {
			return "", http.StatusBadRequest, "incomplete request" // the server's own answer
		}
		return "", http.StatusBadRequest, "the verification failed"
	}
	ctx := context.Background()
	id := protocol.NewID()
	_, err := e.c.RevealSAS(ctx, e.addr, e.server.ID, id, "cut short")
	if !errors.Is(err, ErrIncompleteRequest) || errors.Is(err, ErrConnectionLost) || errors.Is(err, ErrUnreachable) {
		t.Errorf("incomplete request: %v, want ErrIncompleteRequest only", err)
	}
	_, err = e.c.RevealSAS(ctx, e.addr, e.server.ID, id, protocol.NewSASNonce())
	if err == nil || errors.Is(err, ErrIncompleteRequest) || errors.Is(err, ErrConnectionLost) || errors.Is(err, ErrUnreachable) ||
		!strings.Contains(err.Error(), "HTTP 400") {
		t.Errorf("refused: %v", err)
	}

	sid, cid := newIdentity(t), newIdentity(t)
	p := newScriptedPeer(t, sid, func(_ *scriptedPeer, c net.Conn, req *http.Request) bool {
		readBody(c, req)
		io.WriteString(c, "HTTP/1.1 400 Bad Request\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{\"status\":\"error\",\"rea")
		return false
	})
	c := NewClient(cid)
	defer c.CloseIdle()
	_, err = c.RevealSAS(ctx, p.addr, sid.ID, id, protocol.NewSASNonce())
	if !errors.Is(err, ErrConnectionLost) || errors.Is(err, ErrIncompleteRequest) {
		t.Errorf("a 400 cut short: %v, want ErrConnectionLost", err)
	}
}

// TestRevealSASWithoutHandler: a Handler that doesn't implement SASHandler answers 404
// for every transfer.
func TestRevealSASWithoutHandler(t *testing.T) {
	sid, cid := newIdentity(t), newIdentity(t)
	h := &fakeHandler{info: protocol.DeviceInfo{ID: sid.ID}}
	h.sas = func(string, string, string) (string, int, string) { return protocol.NewSASNonce(), http.StatusOK, "" }
	srv := NewServer(sid, struct{ Handler }{h}, t.Logf) // only the Handler methods
	port, err := srv.Start(0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	c := NewClient(cid)
	t.Cleanup(c.CloseIdle)
	addr := "127.0.0.1:" + strconv.Itoa(port)
	if _, err := c.RevealSAS(context.Background(), addr, sid.ID, protocol.NewID(), protocol.NewSASNonce()); !errors.Is(err, errTransferUnknown) {
		t.Errorf("RevealSAS: %v", err)
	}
}
