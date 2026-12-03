package peer

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"chimeralink/internal/identity"
	"chimeralink/internal/protocol"
)

const (
	tlsHandshakeTimeout = 10 * time.Second
	// idleConnTimeout closes idle kept-alive connections before the other device's
	// server does (its idleTimeout), so a request is never written onto a connection
	// that the server is closing at that moment (a lost offer could not be retried).
	idleConnTimeout       = 25 * time.Second
	expectContinueTimeout = 5 * time.Second
	transportWriteBuffer  = 256 << 10
	transportReadBuffer   = 64 << 10
)

// errTransferUnknown is returned by Status and Cancel when the receiver does not
// know the transfer (HTTP 404).
var errTransferUnknown = errors.New("peer: the device does not know this transfer")

// Client calls other devices' peer APIs. Safe for concurrent use.
//
// Every call classifies transport failures the same way:
//   - ErrIdentityMismatch: the device at the address is not the expected one.
//   - ErrUnreachable: the request was not completely written (refused, no route, dial
//     or TLS timeout, reset while writing). Nothing reached the other device's
//     handler, so the call may be repeated at another address.
//   - ErrConnectionLost: the whole request was written but the connection failed (or
//     ctx's deadline passed) before the complete answer arrived. The other device may
//     already have acted on it; it must not be repeated at another address.
//   - A cancelled ctx gives an error wrapping context.Canceled and neither sentinel.
//
// A context deadline is wrapped too (errors.Is(err, context.DeadlineExceeded)).
type Client struct {
	id    *identity.Identity
	probe *http.Transport // expectedID == "": keep-alives off, shared

	mu         sync.Mutex
	transports map[string]*http.Transport // by expected device ID
}

// NewClient returns a client that presents id's certificate.
// Transports are cached per expected device ID (keep-alive between offer and upload;
// idle connections are closed after 25 s, before the other device's server drops them
// after 30 s); probes (expectedID == "") use a non-cached transport with keep-alives
// disabled. Dial timeout 5 s; TCP keep-alive 15 s; the underlying TCP conn refreshes a
// 60 s write deadline on every Write so a stalled receiver is detected during uploads
// (no read deadline — the response to a long upload/long-poll arrives late).
func NewClient(id *identity.Identity) *Client {
	c := &Client{id: id, transports: make(map[string]*http.Transport)}
	if id != nil {
		c.probe = c.newTransport("", false)
	}
	return c
}

func (c *Client) transport(expectedID string) *http.Transport {
	if expectedID == "" {
		return c.probe
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	t, ok := c.transports[expectedID]
	if !ok {
		t = c.newTransport(expectedID, true)
		c.transports[expectedID] = t
	}
	return t
}

func (c *Client) newTransport(expectedID string, keepAlive bool) *http.Transport {
	dialer := &net.Dialer{
		Timeout: dialTimeout,
		KeepAliveConfig: net.KeepAliveConfig{
			Enable: true, Idle: keepAliveIdle, Interval: keepAliveInterval, Count: keepAliveCount,
		},
	}
	var protos http.Protocols
	protos.SetHTTP1(true)
	return &http.Transport{
		Proxy: nil, // peers are on the LAN; never use a proxy
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := dialer.DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			return &writeDeadlineConn{Conn: conn, timeout: stallTimeout}, nil
		},
		TLSClientConfig:        c.tlsConfig(expectedID),
		TLSHandshakeTimeout:    tlsHandshakeTimeout,
		DisableKeepAlives:      !keepAlive,
		DisableCompression:     true,
		MaxIdleConnsPerHost:    4,
		IdleConnTimeout:        idleConnTimeout,
		ExpectContinueTimeout:  expectContinueTimeout,
		MaxResponseHeaderBytes: maxHeaderBytes,
		WriteBufferSize:        transportWriteBuffer,
		ReadBufferSize:         transportReadBuffer,
		Protocols:              &protos,
	}
}

// tlsConfig pins the server's SPKI fingerprint to expectedID (any key when probing;
// Info then checks that the announced ID matches the key).
func (c *Client) tlsConfig(expectedID string) *tls.Config {
	return &tls.Config{
		Certificates: []tls.Certificate{c.id.Certificate},
		// Device certificates are self-signed; the key fingerprint check below
		// replaces CA verification.
		InsecureSkipVerify: true,
		MinVersion:         tls.VersionTLS13,
		NextProtos:         []string{"http/1.1"},
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			if len(raw) == 0 {
				return fmt.Errorf("%w: no certificate", ErrIdentityMismatch)
			}
			fp, err := identity.FingerprintDER(raw[0])
			if err != nil {
				return fmt.Errorf("%w: %v", ErrIdentityMismatch, err)
			}
			if expectedID != "" && fp != expectedID {
				return fmt.Errorf("%w: expected %s, got %s", ErrIdentityMismatch, identity.ShortID(expectedID), identity.ShortID(fp))
			}
			return nil
		},
	}
}

// CloseIdle closes idle cached connections.
func (c *Client) CloseIdle() {
	c.mu.Lock()
	ts := make([]*http.Transport, 0, len(c.transports)+1)
	for _, t := range c.transports {
		ts = append(ts, t)
	}
	c.mu.Unlock()
	if c.probe != nil {
		ts = append(ts, c.probe)
	}
	for _, t := range ts {
		t.CloseIdleConnections()
	}
}

// Info fetches GET /api/v1/info from addr ("ip:port"). If expectedID != "" the TLS
// fingerprint must equal it; in all cases the returned info.ID must equal the TLS
// fingerprint (else ErrIdentityMismatch). Transport failures are classified as for
// every call (see the Client type).
func (c *Client) Info(ctx context.Context, addr, expectedID string) (protocol.DeviceInfo, error) {
	resp, err := c.do(ctx, request{method: http.MethodGet, addr: addr, expectedID: expectedID, path: protocol.PathInfo})
	if err != nil {
		return protocol.DeviceInfo{}, err
	}
	defer drainClose(resp.Body)
	fp := ""
	if resp.TLS != nil && len(resp.TLS.PeerCertificates) > 0 {
		fp = identity.FingerprintCert(resp.TLS.PeerCertificates[0])
	}
	if resp.StatusCode != http.StatusOK {
		return protocol.DeviceInfo{}, fmt.Errorf("peer: info from %s: HTTP %d", addr, resp.StatusCode)
	}
	var info protocol.DeviceInfo
	if lost, err := decodeAnswer(ctx, addr, resp, maxInfoBytes, &info); err != nil {
		if lost != nil {
			return protocol.DeviceInfo{}, lost
		}
		return protocol.DeviceInfo{}, c.bodyErr(ctx, fmt.Errorf("peer: info from %s: %w", addr, err))
	}
	if fp == "" || info.ID != fp || expectedID != "" && fp != expectedID {
		return protocol.DeviceInfo{}, fmt.Errorf("%w: %s announced a different device ID", ErrIdentityMismatch, addr)
	}
	return info, nil
}

// Offer posts an offer and waits (long-poll) for the decision. Non-200 responses with a
// JSON OfferResponse body are returned as that response (status "error") with a nil
// error. Transport failures before the offer was completely written wrap
// ErrUnreachable (the offer may be tried at another address); failures after that wrap
// ErrConnectionLost (the receiver may already be showing it: never re-send it).
//
// Cancelling ctx aborts the long-poll (the receiver sees the disconnect and treats
// the offer as cancelled); the returned error then wraps ctx.Err().
func (c *Client) Offer(ctx context.Context, addr, expectedID string, offer *protocol.Offer) (protocol.OfferResponse, error) {
	if offer == nil {
		return protocol.OfferResponse{}, errors.New("peer: nil offer")
	}
	data, err := json.Marshal(offer)
	if err != nil {
		return protocol.OfferResponse{}, fmt.Errorf("peer: encode offer: %w", err)
	}
	if len(data) > protocol.MaxOfferBytes {
		return protocol.OfferResponse{}, errors.New("peer: offer is too large")
	}
	resp, err := c.do(ctx, request{
		method: http.MethodPost, addr: addr, expectedID: expectedID, path: protocol.PathTransfers,
		body: bytes.NewReader(data), size: int64(len(data)), contentType: "application/json",
	})
	if err != nil {
		return protocol.OfferResponse{}, err
	}
	defer drainClose(resp.Body)
	var out protocol.OfferResponse
	if lost, err := decodeAnswer(ctx, addr, resp, maxResponseBytes, &out); err != nil || out.Status == "" {
		if lost != nil {
			return protocol.OfferResponse{}, lost
		}
		return protocol.OfferResponse{}, c.bodyErr(ctx, fmt.Errorf("peer: unexpected answer to offer (HTTP %d)", resp.StatusCode))
	}
	if resp.StatusCode != http.StatusOK {
		out.Status = protocol.StatusError
		out.Token = ""
	}
	return out, nil
}

// Upload streams body (exactly size bytes; ContentLength = size) to
// PUT /api/v1/transfers/{id}/data?token=… and returns the receiver's response.
//
// The request uses "Expect: 100-continue", so a receiver that rejects the upload
// answers before any data is sent. Non-200 responses with a JSON body are returned
// as that response with a nil error (status "error" unless the receiver gave a
// failure status such as "failed" or "cancelled").
func (c *Client) Upload(ctx context.Context, addr, expectedID, transferID, token string, body io.Reader, size int64) (protocol.UploadResponse, error) {
	if size < 0 {
		return protocol.UploadResponse{}, errors.New("peer: negative upload size")
	}
	if !protocol.ValidID(transferID) {
		return protocol.UploadResponse{}, errors.New("peer: invalid transfer ID")
	}
	if size > 0 && body == nil {
		return protocol.UploadResponse{}, errors.New("peer: nil upload body")
	}
	resp, err := c.do(ctx, request{
		method: http.MethodPut, addr: addr, expectedID: expectedID,
		path: protocol.TransferDataPath(transferID), query: url.Values{"token": {token}}.Encode(),
		body: body, size: size, contentType: "application/octet-stream", expectContinue: true,
	})
	if err != nil {
		return protocol.UploadResponse{}, err
	}
	defer drainClose(resp.Body)
	var out protocol.UploadResponse
	if lost, err := decodeAnswer(ctx, addr, resp, maxResponseBytes, &out); err != nil || out.Status == "" {
		if lost != nil {
			return protocol.UploadResponse{}, lost
		}
		return protocol.UploadResponse{}, c.bodyErr(ctx, fmt.Errorf("peer: unexpected answer to upload (HTTP %d)", resp.StatusCode))
	}
	if resp.StatusCode != http.StatusOK {
		switch out.Status {
		case protocol.StatusFailed, protocol.StatusCancelled, protocol.StatusError:
		default:
			out.Status = protocol.StatusError
		}
	}
	return out, nil
}

// Status fetches GET /api/v1/transfers/{id}.
func (c *Client) Status(ctx context.Context, addr, expectedID, transferID string) (protocol.StatusResponse, error) {
	if !protocol.ValidID(transferID) {
		return protocol.StatusResponse{}, errors.New("peer: invalid transfer ID")
	}
	resp, err := c.do(ctx, request{method: http.MethodGet, addr: addr, expectedID: expectedID, path: protocol.TransferPath(transferID)})
	if err != nil {
		return protocol.StatusResponse{}, err
	}
	defer drainClose(resp.Body)
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return protocol.StatusResponse{}, errTransferUnknown
	default:
		return protocol.StatusResponse{}, fmt.Errorf("peer: status: HTTP %d", resp.StatusCode)
	}
	var out protocol.StatusResponse
	if lost, err := decodeAnswer(ctx, addr, resp, maxResponseBytes, &out); err != nil || out.Status == "" {
		if lost != nil {
			return protocol.StatusResponse{}, lost
		}
		return protocol.StatusResponse{}, c.bodyErr(ctx, errors.New("peer: invalid status response"))
	}
	return out, nil
}

// RevealSAS sends the sender's verification nonce of a transfer (POST
// /api/v1/transfers/{id}/sas with a protocol.SASReveal) and returns the receiver's
// verification nonce from its answer (protocol.SASAnswer; the caller checks it against
// the receiver's commitment). Errors: errTransferUnknown for 404, one wrapping
// ErrIncompleteRequest for 400 "incomplete request" (the receiver couldn't read the
// request to its end, so it didn't take the nonce), one naming the HTTP status for any
// other answer than 200, one for a 200 without a nonce, and transport failures
// classified as for every call (an answer cut short wraps ErrConnectionLost).
func (c *Client) RevealSAS(ctx context.Context, addr, expectedID, transferID, nonce string) (string, error) {
	if !protocol.ValidID(transferID) {
		return "", errors.New("peer: invalid transfer ID")
	}
	data, err := json.Marshal(protocol.SASReveal{Nonce: nonce})
	if err != nil {
		return "", fmt.Errorf("peer: encode verification nonce: %w", err)
	}
	resp, err := c.do(ctx, request{
		method: http.MethodPost, addr: addr, expectedID: expectedID, path: protocol.TransferSASPath(transferID),
		body: bytes.NewReader(data), size: int64(len(data)), contentType: "application/json",
	})
	if err != nil {
		return "", err
	}
	defer drainClose(resp.Body)
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return "", errTransferUnknown
	case http.StatusBadRequest:
		var refusal struct {
			Reason string `json:"reason"`
		}
		lost, err := decodeAnswer(ctx, addr, resp, maxResponseBytes, &refusal)
		switch {
		case lost != nil:
			return "", lost // whether the receiver took the nonce is unknown
		case err == nil && refusal.Reason == reasonIncompleteRequest:
			return "", fmt.Errorf("%w: %s", ErrIncompleteRequest, addr)
		}
		return "", fmt.Errorf("peer: verification nonce: HTTP %d", resp.StatusCode)
	default:
		return "", fmt.Errorf("peer: verification nonce: HTTP %d", resp.StatusCode)
	}
	var out protocol.SASAnswer
	if lost, err := decodeAnswer(ctx, addr, resp, maxResponseBytes, &out); err != nil || out.SASNonce == "" {
		if lost != nil {
			return "", lost
		}
		return "", c.bodyErr(ctx, errors.New("peer: invalid answer to the verification nonce"))
	}
	return out.SASNonce, nil
}

// Cancel sends DELETE /api/v1/transfers/{id}.
func (c *Client) Cancel(ctx context.Context, addr, expectedID, transferID string) error {
	if !protocol.ValidID(transferID) {
		return errors.New("peer: invalid transfer ID")
	}
	resp, err := c.do(ctx, request{method: http.MethodDelete, addr: addr, expectedID: expectedID, path: protocol.TransferPath(transferID)})
	if err != nil {
		return err
	}
	drainClose(resp.Body)
	switch resp.StatusCode {
	case http.StatusOK:
		return nil
	case http.StatusNotFound:
		return errTransferUnknown
	default:
		return fmt.Errorf("peer: cancel: HTTP %d", resp.StatusCode)
	}
}

// request describes one peer API call.
type request struct {
	method, addr, expectedID, path, query string
	body                                  io.Reader
	size                                  int64
	contentType                           string
	expectContinue                        bool
}

// do performs a request and maps transport failures: ErrIdentityMismatch for identity
// problems; the context's error when ctx was cancelled; otherwise ErrUnreachable when
// the request was not completely written (dial, TLS or write failures) and
// ErrConnectionLost when it was but no answer arrived (see the Client type).
func (c *Client) do(ctx context.Context, rq request) (*http.Response, error) {
	if c == nil || c.id == nil {
		return nil, errors.New("peer: client has no identity")
	}
	if _, _, err := net.SplitHostPort(rq.addr); err != nil {
		return nil, fmt.Errorf("%w: invalid address %q", ErrUnreachable, rq.addr)
	}
	u := url.URL{Scheme: "https", Host: rq.addr, Path: rq.path, RawQuery: rq.query}
	var body io.Reader = http.NoBody // ContentLength 0 with a non-nil body would mean "unknown"
	var counted *countingBody
	if rq.size > 0 && rq.body != nil {
		counted = &countingBody{r: rq.body}
		body = counted
	}
	// sent records whether the current attempt (the transport retries some requests
	// on a new connection, which starts with GetConn) wrote the whole request.
	var sent atomic.Bool
	trace := &httptrace.ClientTrace{
		GetConn: func(string) { sent.Store(false) },
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			// A request waiting for "100 Continue" reports success without its
			// body when the connection closes first: count the body bytes too.
			sent.Store(info.Err == nil && (counted == nil || counted.n.Load() >= rq.size))
		},
	}
	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), rq.method, u.String(), body)
	if err != nil {
		return nil, fmt.Errorf("peer: build request: %w", err)
	}
	if counted != nil {
		req.ContentLength = rq.size
		req.GetBody = nil // never replay a body
		if rq.expectContinue {
			req.Header.Set("Expect", "100-continue")
		}
	}
	if rq.contentType != "" {
		req.Header.Set("Content-Type", rq.contentType)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.transport(rq.expectedID).RoundTrip(req)
	if err != nil {
		if errors.Is(err, ErrIdentityMismatch) {
			return nil, err
		}
		return nil, connErr(ctx, rq.addr, err, sent.Load())
	}
	return resp, nil
}

// connErr classifies a connection failure. sent means the whole request had been
// written (or an answer had started to arrive): the other device may have acted on
// it, so the failure wraps ErrConnectionLost instead of ErrUnreachable. A cancelled ctx
// wins over both; a ctx deadline is wrapped together with the class.
func connErr(ctx context.Context, addr string, err error, sent bool) error {
	class := ErrUnreachable
	if sent {
		class = ErrConnectionLost
	}
	switch ctxErr := ctx.Err(); {
	case errors.Is(ctxErr, context.Canceled):
		return fmt.Errorf("peer: request to %s cancelled: %w", addr, ctxErr)
	case ctxErr != nil:
		return fmt.Errorf("%w: %s: %w", class, addr, ctxErr)
	}
	return fmt.Errorf("%w: %s: %v", class, addr, err)
}

// decodeAnswer decodes the JSON answer in resp's body (at most limit bytes). err is
// the decoding error; lost is non-nil when that error came from the connection
// breaking before the whole answer arrived (it wraps ErrConnectionLost or the
// context's error) rather than from an invalid answer.
func decodeAnswer(ctx context.Context, addr string, resp *http.Response, limit int64, v any) (lost, err error) {
	ar := &answerReader{r: resp.Body}
	if err = decodeJSON(io.LimitReader(ar, limit), v); err != nil && ar.err != nil {
		lost = connErr(ctx, addr, ar.err, true)
	}
	return lost, err
}

// answerReader remembers the first error other than io.EOF met while reading a
// response body: the connection broke (or the answer was cut short).
type answerReader struct {
	r   io.Reader
	err error
}

func (a *answerReader) Read(p []byte) (int, error) {
	n, err := a.r.Read(p)
	if err != nil && err != io.EOF && a.err == nil {
		a.err = err
	}
	return n, err
}

// countingBody is a request body that counts the bytes the transport has read from
// it. Close is passed on (the transport uses it to stop a body blocked in Read).
type countingBody struct {
	r io.Reader
	n atomic.Int64
}

func (b *countingBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	b.n.Add(int64(n))
	return n, err
}

func (b *countingBody) Close() error {
	if c, ok := b.r.(io.Closer); ok {
		return c.Close()
	}
	return nil
}

// bodyErr prefers the context's error when reading a response body failed because
// the request was cancelled.
func (c *Client) bodyErr(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("%w (%w)", err, ctxErr)
	}
	return err
}

// drainClose reads a little of what is left (so the connection can be reused) and
// closes the body.
func drainClose(rc io.ReadCloser) {
	_, _ = io.Copy(io.Discard, io.LimitReader(rc, 64<<10))
	_ = rc.Close()
}

// writeDeadlineConn refreshes a write deadline before every Write, so a peer that
// stops reading makes writes fail after the timeout instead of hanging forever.
// There is deliberately no read deadline: answers to long-polls and uploads may take
// minutes.
type writeDeadlineConn struct {
	net.Conn
	timeout time.Duration
}

func (c *writeDeadlineConn) Write(p []byte) (int, error) {
	if err := c.Conn.SetWriteDeadline(time.Now().Add(c.timeout)); err != nil {
		return 0, err
	}
	return c.Conn.Write(p)
}
