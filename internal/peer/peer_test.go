package peer

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"chimeralink/internal/identity"
	"chimeralink/internal/protocol"
)

// fakeHandler records calls and lets each test script the answers.
type fakeHandler struct {
	info    protocol.DeviceInfo
	offer   func(ctx context.Context, senderID string, o *protocol.Offer) (int, protocol.OfferResponse)
	upload  func(ctx context.Context, senderID, id, token string, body io.Reader, size int64) (int, protocol.UploadResponse)
	status  func(senderID, id string) (protocol.StatusResponse, bool)
	cancel  func(senderID, id string) bool
	sas     func(senderID, id, nonce string) (string, int, string) // nil: every transfer is unknown
	trusted func(senderID string) bool                             // nil: nobody is trusted
	// precheck answers PrecheckOffer (nil: every offer may be read).
	precheck  func(senderID, remoteAddr string, size int64) (protocol.OfferResponse, bool)
	mu        sync.Mutex
	lastAddr  string
	offersBy  map[string]int // HandleOffer calls by sender ID
	prechecks []precheckCall
}

// precheckCall records the arguments of one PrecheckOffer call.
type precheckCall struct {
	senderID, remoteAddr string
	size                 int64
}

func (h *fakeHandler) Info() protocol.DeviceInfo { return h.info }

// IsTrustedSender implements TrustChecker.
func (h *fakeHandler) IsTrustedSender(senderID string) bool {
	return h.trusted != nil && h.trusted(senderID)
}

// PrecheckOffer implements OfferPrechecker.
func (h *fakeHandler) PrecheckOffer(senderID, remoteAddr string, size int64) (protocol.OfferResponse, bool) {
	h.mu.Lock()
	h.prechecks = append(h.prechecks, precheckCall{senderID, remoteAddr, size})
	h.mu.Unlock()
	if h.precheck == nil {
		return protocol.OfferResponse{}, true
	}
	return h.precheck(senderID, remoteAddr, size)
}

// lastPrecheck returns the latest PrecheckOffer call (zero if there was none).
func (h *fakeHandler) lastPrecheck() precheckCall {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.prechecks) == 0 {
		return precheckCall{}
	}
	return h.prechecks[len(h.prechecks)-1]
}

// offersFrom returns how many offers from senderID reached HandleOffer.
func (h *fakeHandler) offersFrom(senderID string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.offersBy[senderID]
}

func (h *fakeHandler) HandleOffer(ctx context.Context, senderID, remoteAddr string, o *protocol.Offer) (int, protocol.OfferResponse) {
	h.mu.Lock()
	h.lastAddr = remoteAddr
	if h.offersBy == nil {
		h.offersBy = make(map[string]int)
	}
	h.offersBy[senderID]++
	h.mu.Unlock()
	if h.offer == nil {
		return http.StatusOK, protocol.OfferResponse{Status: protocol.StatusAccepted, Token: "tok"}
	}
	return h.offer(ctx, senderID, o)
}

func (h *fakeHandler) HandleUpload(ctx context.Context, senderID, id, token string, body io.Reader, size int64) (int, protocol.UploadResponse) {
	return h.upload(ctx, senderID, id, token, body, size)
}

func (h *fakeHandler) HandleStatus(senderID, id string) (protocol.StatusResponse, bool) {
	if h.status == nil {
		return protocol.StatusResponse{}, false
	}
	return h.status(senderID, id)
}

func (h *fakeHandler) HandleCancel(senderID, id string) bool {
	if h.cancel == nil {
		return false
	}
	return h.cancel(senderID, id)
}

// HandleSAS implements SASHandler.
func (h *fakeHandler) HandleSAS(senderID, id, nonce string) (string, int, string) {
	if h.sas == nil {
		return "", http.StatusNotFound, "unknown transfer"
	}
	return h.sas(senderID, id, nonce)
}

type env struct {
	server, client *identity.Identity
	h              *fakeHandler
	srv            *Server
	c              *Client
	addr           string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	return newEnvLogged(t, t.Logf)
}

// newEnvLogged is newEnv with the server logging to logf.
func newEnvLogged(t *testing.T, logf func(format string, args ...any)) *env {
	t.Helper()
	sid, err := identity.LoadOrCreate(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cid, err := identity.LoadOrCreate(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h := &fakeHandler{info: protocol.DeviceInfo{ID: sid.ID, Name: "Server", Protocol: protocol.Version}}
	srv := NewServer(sid, h, logf)
	port, err := srv.Start(0)
	if err != nil {
		t.Fatal(err)
	}
	if port == 0 || srv.Port() != port {
		t.Fatalf("Start returned port %d, Port() = %d", port, srv.Port())
	}
	c := NewClient(cid)
	t.Cleanup(func() {
		c.CloseIdle()
		srv.Close()
	})
	return &env{server: sid, client: cid, h: h, srv: srv, c: c, addr: "127.0.0.1:" + strconv.Itoa(port)}
}

// rawClient is a plain HTTPS client presenting id's certificate (or none).
func rawClient(id *identity.Identity) *http.Client {
	cfg := &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS13}
	if id != nil {
		cfg.Certificates = []tls.Certificate{id.Certificate}
	}
	return &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: cfg, DisableKeepAlives: true}}
}

func TestInfoPinning(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	info, err := e.c.Info(ctx, e.addr, "")
	if err != nil || info.ID != e.server.ID {
		t.Fatalf("probe: %+v, %v", info, err)
	}
	if _, err := e.c.Info(ctx, e.addr, e.server.ID); err != nil {
		t.Fatalf("pinned: %v", err)
	}
	if _, err := e.c.Info(ctx, e.addr, e.client.ID); !errors.Is(err, ErrIdentityMismatch) {
		t.Fatalf("wrong pin: %v, want ErrIdentityMismatch", err)
	}
	// /info announcing an ID that is not the TLS key.
	e.h.info.ID = e.client.ID
	if _, err := e.c.Info(ctx, e.addr, ""); !errors.Is(err, ErrIdentityMismatch) {
		t.Fatalf("lying /info: %v, want ErrIdentityMismatch", err)
	}
}

func TestUnreachable(t *testing.T) {
	e := newEnv(t)
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := ln.Addr().String()
	ln.Close()
	for _, addr := range []string{dead, "not-an-address"} {
		if _, err := e.c.Info(context.Background(), addr, ""); !errors.Is(err, ErrUnreachable) {
			t.Errorf("Info(%s): %v, want ErrUnreachable", addr, err)
		}
		_, err := e.c.Offer(context.Background(), addr, e.server.ID, &protocol.Offer{})
		if !errors.Is(err, ErrUnreachable) {
			t.Errorf("Offer(%s): %v, want ErrUnreachable", addr, err)
		}
	}
	// A context deadline is "unreachable" too, and still recognisable as a timeout.
	ctx, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	time.Sleep(time.Millisecond)
	if _, err := e.c.Info(ctx, e.addr, ""); !errors.Is(err, ErrUnreachable) || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("expired ctx: %v", err)
	}
}

func TestServerTLSAndRoutes(t *testing.T) {
	e := newEnv(t)
	base := "https://" + e.addr
	c := rawClient(e.client)

	// No client certificate: the handshake is refused.
	if resp, err := rawClient(nil).Get(base + protocol.PathInfo); err == nil {
		resp.Body.Close()
		t.Error("request without a client certificate succeeded")
	}
	// TLS 1.2 is refused.
	old := &tls.Config{InsecureSkipVerify: true, MaxVersion: tls.VersionTLS12, Certificates: []tls.Certificate{e.client.Certificate}}
	if conn, err := tls.Dial("tcp", e.addr, old); err == nil {
		conn.Close()
		t.Error("TLS 1.2 handshake succeeded")
	}

	tests := []struct {
		method, path string
		body         io.Reader
		chunked      bool
		want         int
	}{
		{"GET", protocol.PathInfo, nil, false, 200},
		{"GET", "/nope", nil, false, 404},
		{"POST", protocol.PathInfo, nil, false, 404},
		{"GET", protocol.PathTransfers, nil, false, 404},
		{"GET", protocol.TransferPath(protocol.NewID()), nil, false, 404},
		{"DELETE", protocol.TransferPath(protocol.NewID()), nil, false, 404},
		{"PUT", protocol.TransferDataPath(protocol.NewID()), strings.NewReader("x"), true, 411},
		{"POST", protocol.PathTransfers, strings.NewReader("{not json"), false, 400},
		{"POST", protocol.PathTransfers, strings.NewReader(`{"transfer_id":"x"} trailing`), false, 400},
		{"POST", protocol.TransferSASPath(protocol.NewID()), strings.NewReader(`{"nonce":"x"}`), false, 404},
		{"GET", protocol.TransferSASPath(protocol.NewID()), nil, false, 404},
	}
	for _, tt := range tests {
		req, _ := http.NewRequest(tt.method, base+tt.path, tt.body)
		if tt.chunked {
			req.ContentLength = -1
			req.Body = io.NopCloser(tt.body)
		}
		resp, err := c.Do(req)
		if err != nil {
			t.Errorf("%s %s: %v", tt.method, tt.path, err)
			continue
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != tt.want {
			t.Errorf("%s %s = %d, want %d", tt.method, tt.path, resp.StatusCode, tt.want)
		}
		if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Errorf("%s %s: Content-Type %q", tt.method, tt.path, ct)
		}
	}
}

func TestOfferTooLarge(t *testing.T) {
	e := newEnv(t)
	called := atomic.Bool{}
	e.h.offer = func(context.Context, string, *protocol.Offer) (int, protocol.OfferResponse) {
		called.Store(true)
		return 200, protocol.OfferResponse{Status: protocol.StatusAccepted}
	}
	big := bytes.Repeat([]byte(" "), protocol.MaxOfferBytes+10)
	copy(big, `{"transfer_id":"`)
	// Expect: 100-continue lets the client see the early 413 instead of racing it
	// with a "broken pipe" while still writing the body.
	req, _ := http.NewRequest(http.MethodPost, "https://"+e.addr+protocol.PathTransfers, bytes.NewReader(big))
	req.Header.Set("Expect", "100-continue")
	c := rawClient(e.client)
	c.Transport.(*http.Transport).ExpectContinueTimeout = 5 * time.Second
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge || called.Load() {
		t.Errorf("status %d, handler called %v", resp.StatusCode, called.Load())
	}
}

func TestOfferRoundTrip(t *testing.T) {
	e := newEnv(t)
	var gotSender string
	e.h.offer = func(_ context.Context, senderID string, o *protocol.Offer) (int, protocol.OfferResponse) {
		gotSender = senderID
		if o.TransferID == "bad" {
			return http.StatusBadRequest, protocol.OfferResponse{Status: protocol.StatusError, Reason: "invalid offer"}
		}
		if o.TransferID == "weird" {
			return http.StatusForbidden, protocol.OfferResponse{Status: protocol.StatusAccepted, Token: "x"}
		}
		return http.StatusOK, protocol.OfferResponse{Status: protocol.StatusDeclined, Reason: "Declined by Server"}
	}
	resp, err := e.c.Offer(context.Background(), e.addr, e.server.ID, &protocol.Offer{TransferID: protocol.NewID()})
	if err != nil || resp.Status != protocol.StatusDeclined || resp.Reason != "Declined by Server" {
		t.Fatalf("decline: %+v, %v", resp, err)
	}
	if gotSender != e.client.ID {
		t.Errorf("handler saw sender %s, want %s", gotSender, e.client.ID)
	}
	e.h.mu.Lock()
	if !strings.HasPrefix(e.h.lastAddr, "127.0.0.1:") {
		t.Errorf("remoteAddr = %q", e.h.lastAddr)
	}
	e.h.mu.Unlock()
	resp, err = e.c.Offer(context.Background(), e.addr, e.server.ID, &protocol.Offer{TransferID: "bad"})
	if err != nil || resp.Status != protocol.StatusError || resp.Reason != "invalid offer" {
		t.Errorf("400: %+v, %v", resp, err)
	}
	resp, err = e.c.Offer(context.Background(), e.addr, e.server.ID, &protocol.Offer{TransferID: "weird"})
	if err != nil || resp.Status != protocol.StatusError || resp.Token != "" {
		t.Errorf("non-200 must never count as accepted: %+v, %v", resp, err)
	}
	// Pinned to the wrong device.
	_, err = e.c.Offer(context.Background(), e.addr, e.client.ID, &protocol.Offer{TransferID: protocol.NewID()})
	if !errors.Is(err, ErrIdentityMismatch) {
		t.Errorf("wrong pin: %v", err)
	}
}

func TestOfferCancelAbortsLongPoll(t *testing.T) {
	e := newEnv(t)
	handlerDone := make(chan time.Duration, 1)
	e.h.offer = func(ctx context.Context, _ string, _ *protocol.Offer) (int, protocol.OfferResponse) {
		start := time.Now()
		select {
		case <-ctx.Done():
		case <-time.After(10 * time.Second):
		}
		handlerDone <- time.Since(start)
		return 200, protocol.OfferResponse{Status: protocol.StatusCancelled}
	}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(200*time.Millisecond, cancel)
	start := time.Now()
	_, err := e.c.Offer(ctx, e.addr, e.server.ID, &protocol.Offer{TransferID: protocol.NewID()})
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrUnreachable) {
		t.Errorf("Offer after cancel: %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("Offer returned after %v", d)
	}
	select {
	case d := <-handlerDone:
		if d > 3*time.Second {
			t.Errorf("handler noticed the disconnect after %v", d)
		}
	case <-time.After(5 * time.Second):
		t.Error("handler context was not cancelled by the disconnect")
	}
}

func TestUploadStatusCancel(t *testing.T) {
	e := newEnv(t)
	id := protocol.NewID()
	payload := bytes.Repeat([]byte("0123456789"), 100_000)
	e.h.upload = func(_ context.Context, senderID, tid, token string, body io.Reader, size int64) (int, protocol.UploadResponse) {
		if senderID != e.client.ID || tid != id || token != "s3cret" || size != int64(len(payload)) {
			return 400, protocol.UploadResponse{Status: protocol.StatusError, Reason: fmt.Sprintf("bad call %s %s %s %d", senderID, tid, token, size)}
		}
		got, err := io.ReadAll(body)
		if err != nil || !bytes.Equal(got, payload) {
			return 400, protocol.UploadResponse{Status: protocol.StatusError, Reason: "bad body"}
		}
		return 200, protocol.UploadResponse{Status: protocol.StatusDone, Received: 1}
	}
	resp, err := e.c.Upload(context.Background(), e.addr, e.server.ID, id, "s3cret", bytes.NewReader(payload), int64(len(payload)))
	if err != nil || resp.Status != protocol.StatusDone || resp.Received != 1 {
		t.Fatalf("upload: %+v, %v", resp, err)
	}

	e.h.status = func(senderID, tid string) (protocol.StatusResponse, bool) {
		return protocol.StatusResponse{Status: protocol.StatusFailed, Reason: "disk full", DoneBytes: 7}, tid == id
	}
	st, err := e.c.Status(context.Background(), e.addr, e.server.ID, id)
	if err != nil || st.Status != protocol.StatusFailed || st.DoneBytes != 7 {
		t.Errorf("status: %+v, %v", st, err)
	}
	if _, err := e.c.Status(context.Background(), e.addr, e.server.ID, protocol.NewID()); err == nil {
		t.Error("status of an unknown transfer succeeded")
	}
	e.h.cancel = func(_, tid string) bool { return tid == id }
	if err := e.c.Cancel(context.Background(), e.addr, e.server.ID, id); err != nil {
		t.Errorf("cancel: %v", err)
	}
	if err := e.c.Cancel(context.Background(), e.addr, e.server.ID, protocol.NewID()); err == nil {
		t.Error("cancel of an unknown transfer succeeded")
	}

	// Zero-byte uploads carry Content-Length: 0.
	e.h.upload = func(_ context.Context, _, _, _ string, body io.Reader, size int64) (int, protocol.UploadResponse) {
		n, _ := io.Copy(io.Discard, body)
		if size != 0 || n != 0 {
			return 400, protocol.UploadResponse{Status: protocol.StatusError}
		}
		return 200, protocol.UploadResponse{Status: protocol.StatusDone}
	}
	if resp, err := e.c.Upload(context.Background(), e.addr, e.server.ID, id, "t", nil, 0); err != nil || resp.Status != protocol.StatusDone {
		t.Errorf("empty upload: %+v, %v", resp, err)
	}
}

// countingReader counts how many bytes the HTTP client pulled from the body.
type countingReader struct {
	r io.Reader
	n atomic.Int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n.Add(int64(n))
	return n, err
}

func TestUploadRejectedBeforeBody(t *testing.T) {
	e := newEnv(t)
	e.h.upload = func(context.Context, string, string, string, io.Reader, int64) (int, protocol.UploadResponse) {
		return http.StatusForbidden, protocol.UploadResponse{Status: protocol.StatusError, Reason: "invalid upload token"}
	}
	body := &countingReader{r: bytes.NewReader(make([]byte, 32<<20))}
	resp, err := e.c.Upload(context.Background(), e.addr, e.server.ID, protocol.NewID(), "wrong", body, 32<<20)
	if err != nil || resp.Status != protocol.StatusError || resp.Reason != "invalid upload token" {
		t.Fatalf("rejected upload: %+v, %v", resp, err)
	}
	if n := body.n.Load(); n != 0 {
		t.Errorf("client sent %d body bytes although the server rejected the upload (Expect: 100-continue)", n)
	}
}

func TestUploadAbortUnblocksRead(t *testing.T) {
	e := newEnv(t)
	readErr := make(chan error, 1)
	elapsed := make(chan time.Duration, 1)
	e.h.upload = func(_ context.Context, _, _, _ string, body io.Reader, _ int64) (int, protocol.UploadResponse) {
		a, ok := body.(interface{ Abort() })
		if !ok {
			readErr <- errors.New("body has no Abort method")
			return 500, protocol.UploadResponse{Status: protocol.StatusError}
		}
		buf := make([]byte, 1024)
		if _, err := io.ReadFull(body, buf); err != nil {
			readErr <- err
			return 500, protocol.UploadResponse{Status: protocol.StatusError}
		}
		start := time.Now()
		time.AfterFunc(100*time.Millisecond, a.Abort)
		_, err := io.ReadFull(body, buf) // the client sends nothing more: blocks until Abort
		elapsed <- time.Since(start)
		readErr <- err
		return http.StatusConflict, protocol.UploadResponse{Status: protocol.StatusCancelled, Reason: "Cancelled by Server"}
	}
	pr, pw := io.Pipe()
	go func() {
		pw.Write(make([]byte, 1024))
		// Then stall until the test ends.
	}()
	t.Cleanup(func() { pw.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	resp, err := e.c.Upload(ctx, e.addr, e.server.ID, protocol.NewID(), "t", pr, 1<<20)
	if got := <-readErr; got == nil {
		t.Error("blocked read was not aborted")
	}
	if d := <-elapsed; d > 2*time.Second {
		t.Errorf("abort took %v", d)
	}
	if err == nil && resp.Status != protocol.StatusCancelled {
		t.Errorf("client got %+v", resp)
	}
}

func TestStartFallsBackWhenPortBusy(t *testing.T) {
	ln, err := net.Listen("tcp4", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	busy := ln.Addr().(*net.TCPAddr).Port
	id, err := identity.LoadOrCreate(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv := NewServer(id, &fakeHandler{}, nil)
	defer srv.Close()
	port, err := srv.Start(busy)
	if err != nil || port == busy || port == 0 {
		t.Fatalf("Start(%d) = %d, %v", busy, port, err)
	}
	if _, err := srv.Start(0); err == nil {
		t.Error("second Start succeeded")
	}
	if err := srv.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	if err := srv.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
}
