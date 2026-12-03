// Package peer implements the device-to-device HTTPS API (mutual TLS 1.3): a Server
// that authenticates callers by certificate fingerprint and dispatches to a Handler,
// and a Client that pins the remote device ID.
//
// Exported API is frozen (docs/SPEC.md §2.3).
package peer

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"

	"chimeralink/internal/protocol"
)

// ErrIdentityMismatch means the remote certificate's fingerprint is not the expected
// device ID (or /info returned an ID different from the TLS fingerprint).
var ErrIdentityMismatch = errors.New("peer: device identity mismatch")

// ErrUnreachable wraps connection-level failures that happened before the whole
// request was written (refused, dial or TLS timeout, no route, reset while writing):
// the other device cannot have acted on it, so it may be tried at another address.
// Use errors.Is(err, ErrUnreachable).
var ErrUnreachable = errors.New("peer: device unreachable")

// ErrConnectionLost wraps a connection failure that happened after the whole request
// was written and before the complete answer arrived (for example a reset while an
// offer waits for the user's decision, an answer cut short, or the caller's deadline
// passing during a long-poll; the error then also wraps context.DeadlineExceeded):
// the other device may already have acted on the request, so it must not be repeated
// at another address. errors.Is(err, ErrUnreachable) is false for it.
var ErrConnectionLost = errors.New("peer: connection lost")

// ErrIncompleteRequest wraps the answer of a device that could not read a request to
// its end because the connection broke or stalled while it arrived (HTTP 400
// {"status":"error","reason":"incomplete request"}). The device did not act on the
// request, so the same request may be sent to it again. Only Client.RevealSAS returns
// it; errors.Is(err, ErrUnreachable) and errors.Is(err, ErrConnectionLost) are false
// for it.
var ErrIncompleteRequest = errors.New("peer: the device didn't receive the whole request")

// reasonIncompleteRequest is the reason the Server answers a verification nonce with
// when it could not read the request to its end (see ErrIncompleteRequest).
const reasonIncompleteRequest = "incomplete request"

// TrustChecker is optionally implemented by a Handler. The Server uses it to tell
// trusted senders from untrusted ones before it reads an offer body (trusted senders
// get their own offer-reading capacity and the larger limits; see Server.Start). It
// must be cheap and safe for concurrent use. A Handler without it trusts nobody.
type TrustChecker interface {
	// IsTrustedSender reports whether senderID (the authenticated caller's device
	// ID) is a trusted device.
	IsTrustedSender(senderID string) bool
}

// OfferPrechecker is optionally implemented by a Handler. Before the Server reads an
// offer body it calls PrecheckOffer with the authenticated sender, its TCP address and
// the declared body size (Content-Length; -1 if unknown). ok == false means the offer
// would be turned down anyway: the Server then answers HTTP 200 with resp (status busy
// or declined, with a reason) without reading or decoding the body. It must be cheap
// and concurrency-safe.
//
// The Server calls it for every offer (trusted senders too) after the trust check and
// after the size checks (413, and 411 for untrusted senders), and before the offer
// takes or waits for a read slot, so refused offers never use one. The unread body is
// discarded for at most 2 s and the connection is closed after the answer. A resp
// whose status is empty or "accepted" is answered "busy", and a token is never sent.
// ok == true only lets the body be read: HandleOffer decides again after decoding.
type OfferPrechecker interface {
	PrecheckOffer(senderID, remoteAddr string, size int64) (resp protocol.OfferResponse, ok bool)
}

// SASHandler is optionally implemented by a Handler: it takes the verification nonce
// that the sender of a transfer reveals (POST /api/v1/transfers/{id}/sas; see
// protocol.SASCode) and gives its own in exchange. nonce is the body's "nonce" member,
// or "" when the body was not a JSON object of at most protocol.MaxSASRevealBytes (a
// body whose reading failed, because the connection broke or stalled, never reaches
// it). It returns the HTTP status code (200 when the nonce was taken: receiverNonce
// is then this device's nonce, which the Handler gives only once the transfer shows
// with its code; 404 unknown transfer or not senderID's; 409 the transfer does not
// wait for a nonce; 400 a malformed nonce) and, for any other code than 200, a reason.
// A Handler without it answers 404 for every transfer. It must be safe for concurrent
// use.
type SASHandler interface {
	HandleSAS(senderID, transferID, nonce string) (receiverNonce string, code int, reason string)
}

// Handler is implemented by the transfer manager. senderID is the authenticated
// caller's device ID (SPKI fingerprint of its client certificate). Every method must be
// safe for concurrent use.
type Handler interface {
	// Info returns this device's DeviceInfo (served at GET /api/v1/info).
	Info() protocol.DeviceInfo

	// HandleOffer decides on an offer. It may block until the user decides; it must
	// return promptly when ctx is done (sender disconnected → treat as cancelled).
	// remoteAddr is the TCP remote "ip:port". Returns the HTTP status code to use
	// (200 for any decision; 400 invalid; 403 sender mismatch) and the response body.
	HandleOffer(ctx context.Context, senderID, remoteAddr string, offer *protocol.Offer) (int, protocol.OfferResponse)

	// HandleUpload consumes body (exactly size bytes expected) for an accepted transfer.
	// It returns after all data is written and placed (or on failure). The returned
	// status code is 200 on success, 4xx/5xx otherwise.
	//
	// The body passed by Server additionally has an Abort() method (detect it with an
	// interface assertion): it makes a Read that is blocked waiting for the network
	// return immediately, and every later Read fail, so a handler can stop a stalled
	// upload at once instead of waiting for the 60 s stall timeout. Abort is a no-op
	// for an empty body, once all size bytes have been read and after HandleUpload
	// returned, so it is safe to call whenever the transfer ends.
	HandleUpload(ctx context.Context, senderID, transferID, token string, body io.Reader, size int64) (int, protocol.UploadResponse)

	// HandleStatus reports the receiver-side status of a transfer offered by senderID.
	HandleStatus(senderID, transferID string) (protocol.StatusResponse, bool)

	// HandleCancel cancels a pending or running incoming transfer offered by senderID.
	HandleCancel(senderID, transferID string) bool
}

// Timeouts and limits shared by the server and the client.
const (
	// stallTimeout is the rolling read deadline of upload bodies (server) and the
	// rolling write deadline of every client connection.
	stallTimeout = 60 * time.Second
	// dialTimeout bounds TCP connection setup.
	dialTimeout = 5 * time.Second
	// keepAliveIdle / keepAliveInterval configure TCP keep-alive probes on both sides,
	// so a peer that vanished during a long-poll is noticed.
	keepAliveIdle     = 15 * time.Second
	keepAliveInterval = 15 * time.Second
	keepAliveCount    = 4
	// maxResponseBytes bounds JSON responses read by the client.
	maxResponseBytes = 1 << 20
	// maxInfoBytes bounds a DeviceInfo response.
	maxInfoBytes = 64 << 10
)

// decodeJSON decodes exactly one JSON value from r and requires that nothing but
// whitespace follows it. It reads r to EOF.
func decodeJSON(r io.Reader, v any) error {
	dec := json.NewDecoder(r)
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		if err == nil {
			return errors.New("unexpected data after JSON value")
		}
		return err
	}
	return nil
}
