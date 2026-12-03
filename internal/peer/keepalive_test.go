package peer

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptrace"
	"sync"
	"testing"
	"time"

	"chimeralink/internal/protocol"
)

// connTracker records which client connections requests used.
type connTracker struct {
	mu    sync.Mutex
	conns []string
}

func (ct *connTracker) ctx() context.Context {
	return httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			ct.mu.Lock()
			ct.conns = append(ct.conns, info.Conn.LocalAddr().String())
			ct.mu.Unlock()
		},
	})
}

func (ct *connTracker) distinct() []string {
	ct.mu.Lock()
	defer ct.mu.Unlock()
	var out []string
	seen := map[string]bool{}
	for _, c := range ct.conns {
		if !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	return out
}

// An upload whose body is empty (or fully read) and that the handler aborts
// afterwards, as the transfer manager does when the transfer ends, must leave the
// kept-alive connection usable: later offers, status and cancel calls (and more empty
// uploads) on the same connection succeed with a live request context.
func TestAbortAfterCompleteUploadKeepsConnection(t *testing.T) {
	e := newEnv(t)
	var (
		mu       sync.Mutex
		stale    []func()
		readBody bool // false: like a transfer of empty files, never touch the body
	)
	e.h.upload = func(ctx context.Context, _, _, _ string, body io.Reader, size int64) (int, protocol.UploadResponse) {
		var n int64
		var err error
		mu.Lock()
		read := readBody
		mu.Unlock()
		if read || size > 0 {
			n, err = io.Copy(io.Discard, body)
		}
		a, ok := body.(interface{ Abort() })
		if !ok {
			return 500, protocol.UploadResponse{Status: protocol.StatusError, Reason: "no Abort"}
		}
		a.Abort() // the transfer is over: the manager aborts the body
		mu.Lock()
		stale = append(stale, a.Abort)
		mu.Unlock()
		switch {
		case err != nil || n != size:
			return 400, protocol.UploadResponse{Status: protocol.StatusError, Reason: fmt.Sprintf("read %d of %d: %v", n, size, err)}
		case ctx.Err() != nil:
			return 500, protocol.UploadResponse{Status: protocol.StatusError, Reason: "request context already done"}
		}
		return 200, protocol.UploadResponse{Status: protocol.StatusDone}
	}
	e.h.offer = func(ctx context.Context, _ string, _ *protocol.Offer) (int, protocol.OfferResponse) {
		if ctx.Err() != nil {
			return 500, protocol.OfferResponse{Status: protocol.StatusError, Reason: "request context already done"}
		}
		return 200, protocol.OfferResponse{Status: protocol.StatusAccepted, Token: "tok"}
	}
	e.h.status = func(string, string) (protocol.StatusResponse, bool) {
		return protocol.StatusResponse{Status: protocol.StatusDone}, true
	}
	e.h.cancel = func(string, string) bool { return true }

	var ct connTracker
	ctx := ct.ctx()
	id := protocol.NewID()
	payload := []byte("0123456789")
	for round := range 4 {
		mu.Lock()
		readBody = round == 1 // reading the empty body first must not matter either
		mu.Unlock()
		if round == 2 {
			// A non-empty upload read to the end behaves the same.
			resp, err := e.c.Upload(ctx, e.addr, e.server.ID, id, "t", bytes.NewReader(payload), int64(len(payload)))
			if err != nil || resp.Status != protocol.StatusDone {
				t.Fatalf("round %d: upload: %+v, %v", round, resp, err)
			}
		} else if resp, err := e.c.Upload(ctx, e.addr, e.server.ID, id, "t", nil, 0); err != nil || resp.Status != protocol.StatusDone {
			t.Fatalf("round %d: empty upload: %+v, %v", round, resp, err)
		}
		// Aborts that come after the answer (the transfer ending later) don't matter.
		mu.Lock()
		for _, abort := range stale {
			abort()
		}
		mu.Unlock()
		time.Sleep(20 * time.Millisecond) // a broken background read would have failed by now
		for i := range 3 {
			resp, err := e.c.Offer(ctx, e.addr, e.server.ID, &protocol.Offer{TransferID: protocol.NewID()})
			if err != nil || resp.Status != protocol.StatusAccepted {
				t.Fatalf("round %d: offer %d after an empty upload: %+v, %v", round, i, resp, err)
			}
		}
		if st, err := e.c.Status(ctx, e.addr, e.server.ID, id); err != nil || st.Status != protocol.StatusDone {
			t.Fatalf("round %d: status: %+v, %v", round, st, err)
		}
		if err := e.c.Cancel(ctx, e.addr, e.server.ID, id); err != nil {
			t.Fatalf("round %d: cancel: %v", round, err)
		}
	}
	if conns := ct.distinct(); len(conns) != 1 {
		t.Errorf("requests used %d connections, want the one kept-alive connection: %v", len(conns), conns)
	}
}

// Abort while the body is only partly read still unblocks the read at once; the
// answer closes the connection (the failed read cancelled its context), and the next
// call works on a new connection.
func TestAbortMidUploadClosesConnection(t *testing.T) {
	e := newEnv(t)
	aborted := make(chan time.Duration, 1)
	e.h.upload = func(_ context.Context, _, _, _ string, body io.Reader, _ int64) (int, protocol.UploadResponse) {
		buf := make([]byte, 1024)
		if _, err := io.ReadFull(body, buf); err != nil {
			return 500, protocol.UploadResponse{Status: protocol.StatusError, Reason: err.Error()}
		}
		start := time.Now()
		time.AfterFunc(100*time.Millisecond, body.(interface{ Abort() }).Abort)
		_, err := io.ReadFull(body, buf) // the client sends nothing more
		aborted <- time.Since(start)
		if !errors.Is(err, errAborted) {
			return 500, protocol.UploadResponse{Status: protocol.StatusError, Reason: fmt.Sprintf("read after Abort: %v", err)}
		}
		return http.StatusConflict, protocol.UploadResponse{Status: protocol.StatusCancelled, Reason: "Cancelled by Server"}
	}
	e.h.offer = func(ctx context.Context, _ string, _ *protocol.Offer) (int, protocol.OfferResponse) {
		if ctx.Err() != nil {
			return 500, protocol.OfferResponse{Status: protocol.StatusError, Reason: "request context already done"}
		}
		return 200, protocol.OfferResponse{Status: protocol.StatusDeclined}
	}
	pr, pw := io.Pipe()
	go pw.Write(make([]byte, 1024)) // then stall until the test ends
	t.Cleanup(func() { pw.Close() })

	var ct connTracker
	ctx, cancel := context.WithTimeout(ct.ctx(), 10*time.Second)
	defer cancel()
	resp, err := e.c.Upload(ctx, e.addr, e.server.ID, protocol.NewID(), "t", pr, 1<<20)
	if d := <-aborted; d > 2*time.Second {
		t.Errorf("Abort took %v to unblock the read", d)
	}
	if err == nil && resp.Status != protocol.StatusCancelled {
		t.Errorf("upload answer %+v", resp)
	}
	if r, err := e.c.Offer(ctx, e.addr, e.server.ID, &protocol.Offer{TransferID: protocol.NewID()}); err != nil || r.Status != protocol.StatusDeclined {
		t.Errorf("offer after an aborted upload: %+v, %v", r, err)
	}
	if conns := ct.distinct(); len(conns) != 2 {
		t.Errorf("connections used: %v, want a new one after the aborted upload", conns)
	}
}

// The same class of problem: a body read that fails (here: Abort while the rest is still
// coming, without "Expect: 100-continue") cancels the connection's context inside
// net/http, so the answer must close the connection instead of keeping it alive for
// the next request.
func TestFailedBodyReadClosesConnection(t *testing.T) {
	e := newEnv(t)
	abortDone := make(chan struct{})
	e.h.upload = func(_ context.Context, _, _, _ string, body io.Reader, _ int64) (int, protocol.UploadResponse) {
		defer close(abortDone)
		buf := make([]byte, 500)
		if _, err := io.ReadFull(body, buf); err != nil {
			return 500, protocol.UploadResponse{Status: protocol.StatusError, Reason: err.Error()}
		}
		time.AfterFunc(50*time.Millisecond, body.(interface{ Abort() }).Abort)
		io.ReadFull(body, buf) // blocks until Abort
		return http.StatusConflict, protocol.UploadResponse{Status: protocol.StatusCancelled, Reason: "Cancelled by Server"}
	}
	c := dialRaw(t, e.addr, e.client)
	fmt.Fprintf(c, "PUT %s?token=t HTTP/1.1\r\nHost: peer\r\nContent-Length: 1000\r\n\r\n", protocol.TransferDataPath(protocol.NewID()))
	c.Write(make([]byte, 500))
	<-abortDone
	c.Write(make([]byte, 500)) // the rest arrives after all: the connection is in sync again
	br := bufio.NewReader(c)
	resp, out := readOfferAnswer(t, c, br, 5*time.Second)
	if resp.StatusCode != http.StatusConflict || out.Status != protocol.StatusCancelled {
		t.Errorf("answer %d %+v", resp.StatusCode, out)
	}
	if !resp.Close {
		t.Error("the connection is kept alive after a failed body read (its context is cancelled)")
	}
}

// Rejecting an upload without reading it (for example a wrong token) answers with
// "Connection: close", and net/http only waits a short time for the unread rest.
func TestUnreadBodyIsDrainedBriefly(t *testing.T) {
	shrink(t, map[*time.Duration]time.Duration{&drainTimeout: 200 * time.Millisecond})
	e := newEnv(t)
	e.h.upload = func(context.Context, string, string, string, io.Reader, int64) (int, protocol.UploadResponse) {
		return http.StatusForbidden, protocol.UploadResponse{Status: protocol.StatusError, Reason: "invalid upload token"}
	}
	c := dialRaw(t, e.addr, e.client)
	// No "Expect: 100-continue", 1000 bytes announced, 10 sent, then silence.
	fmt.Fprintf(c, "PUT %s?token=x HTTP/1.1\r\nHost: peer\r\nContent-Length: 1000\r\n\r\n0123456789", protocol.TransferDataPath(protocol.NewID()))
	br := bufio.NewReader(c)
	resp, out := readOfferAnswer(t, c, br, 5*time.Second)
	if resp.StatusCode != http.StatusForbidden || out.Reason != "invalid upload token" || !resp.Close {
		t.Errorf("answer %d %+v close=%v", resp.StatusCode, out, resp.Close)
	}
	// The server gives up on the unread rest soon and closes the connection.
	start := time.Now()
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := br.ReadByte(); err == nil {
		t.Error("data after the answer")
	} else if d := time.Since(start); d > 3*time.Second {
		t.Errorf("connection closed after %v (%v)", d, err)
	}
}

// Abort racing the read of the last bytes (the transfer ending just as the upload
// completes) must never leave a kept-alive connection with a cancelled context: when
// the server keeps the connection, the next request on it gets a live context,
// whichever way the race went.
func TestAbortRacingEndOfBody(t *testing.T) {
	e := newEnv(t)
	const size, tail = 64 << 10, 1 << 10
	e.h.upload = func(_ context.Context, _, _, _ string, body io.Reader, n int64) (int, protocol.UploadResponse) {
		a := body.(interface{ Abort() })
		buf := make([]byte, 4096)
		var got int64
		fired := false
		for {
			if !fired && n-got <= tail {
				fired = true
				time.AfterFunc(time.Duration(rand.IntN(1500))*time.Microsecond, a.Abort)
			}
			k, err := body.Read(buf)
			got += int64(k)
			if err != nil {
				break
			}
		}
		if got == n {
			return 200, protocol.UploadResponse{Status: protocol.StatusDone}
		}
		return http.StatusConflict, protocol.UploadResponse{Status: protocol.StatusCancelled}
	}
	e.h.offer = func(ctx context.Context, _ string, _ *protocol.Offer) (int, protocol.OfferResponse) {
		if ctx.Err() != nil {
			return 500, protocol.OfferResponse{Status: protocol.StatusError, Reason: "request context already done"}
		}
		return 200, protocol.OfferResponse{Status: protocol.StatusDeclined}
	}
	offer := `{"transfer_id":"` + protocol.NewID() + `"}`
	outcomes := map[string]int{}
	for i := range 200 {
		c := dialRaw(t, e.addr, e.client)
		br := bufio.NewReader(c)
		fmt.Fprintf(c, "PUT %s?token=t HTTP/1.1\r\nHost: peer\r\nContent-Length: %d\r\n\r\n", protocol.TransferDataPath(protocol.NewID()), size)
		c.Write(make([]byte, size-tail))
		time.Sleep(time.Duration(rand.IntN(1500)) * time.Microsecond)
		c.Write(make([]byte, tail))
		resp, out := readOfferAnswer(t, c, br, 5*time.Second)
		outcomes[fmt.Sprintf("%d %s close=%v", resp.StatusCode, out.Status, resp.Close)]++
		if !resp.Close {
			// Kept alive: the next request on this connection must work.
			fmt.Fprintf(c, "POST %s HTTP/1.1\r\nHost: peer\r\nContent-Length: %d\r\n\r\n%s", protocol.PathTransfers, len(offer), offer)
			resp, out = readOfferAnswer(t, c, br, 5*time.Second)
			if resp.StatusCode != http.StatusOK || out.Status != protocol.StatusDeclined {
				t.Fatalf("iteration %d: offer on the kept-alive connection: %d %+v", i, resp.StatusCode, out)
			}
		}
		c.Close()
	}
	t.Logf("upload outcomes: %v", outcomes)
}
