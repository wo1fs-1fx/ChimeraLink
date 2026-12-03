package peer

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"chimeralink/internal/identity"
	"chimeralink/internal/protocol"
)

// clientCall is one Client method, called against addr pinned to expectedID.
type clientCall struct {
	name string
	call func(ctx context.Context, c *Client, addr, expectedID string) error
}

func clientCalls() []clientCall {
	id := protocol.NewID()
	return []clientCall{
		{"Info", func(ctx context.Context, c *Client, addr, exp string) error {
			_, err := c.Info(ctx, addr, exp)
			return err
		}},
		{"Offer", func(ctx context.Context, c *Client, addr, exp string) error {
			_, err := c.Offer(ctx, addr, exp, &protocol.Offer{TransferID: id, Kind: protocol.KindText, Text: "hello"})
			return err
		}},
		{"Upload", func(ctx context.Context, c *Client, addr, exp string) error {
			_, err := c.Upload(ctx, addr, exp, id, "tok", bytes.NewReader(make([]byte, 100_000)), 100_000)
			return err
		}},
		{"Upload (empty)", func(ctx context.Context, c *Client, addr, exp string) error {
			_, err := c.Upload(ctx, addr, exp, id, "tok", nil, 0)
			return err
		}},
		{"Status", func(ctx context.Context, c *Client, addr, exp string) error {
			_, err := c.Status(ctx, addr, exp, id)
			return err
		}},
		{"Cancel", func(ctx context.Context, c *Client, addr, exp string) error {
			return c.Cancel(ctx, addr, exp, id)
		}},
	}
}

// When the device reads the whole request and then the connection
// breaks before an answer, every call fails with ErrConnectionLost, not ErrUnreachable
// (the device may have acted on it: it must not be repeated at another address).
func TestConnectionLostAfterRequestWritten(t *testing.T) {
	sid, cid := newIdentity(t), newIdentity(t)
	p := newScriptedPeer(t, sid, func(_ *scriptedPeer, c net.Conn, req *http.Request) bool {
		readBody(c, req)
		return false // drop the connection without an answer
	})
	c := NewClient(cid)
	defer c.CloseIdle()
	for _, cc := range clientCalls() {
		err := cc.call(context.Background(), c, p.addr, sid.ID)
		if !errors.Is(err, ErrConnectionLost) || errors.Is(err, ErrUnreachable) || errors.Is(err, ErrIdentityMismatch) {
			t.Errorf("%s: %v, want ErrConnectionLost only", cc.name, err)
		}
	}
}

// An answer cut short by the connection breaking is a lost connection too, not an
// invalid answer.
func TestConnectionLostWhileReadingAnswer(t *testing.T) {
	sid, cid := newIdentity(t), newIdentity(t)
	p := newScriptedPeer(t, sid, func(_ *scriptedPeer, c net.Conn, req *http.Request) bool {
		readBody(c, req)
		io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{\"status\":")
		return false
	})
	c := NewClient(cid)
	defer c.CloseIdle()
	for _, cc := range clientCalls() {
		if cc.name == "Cancel" {
			continue // its answer is the status code alone
		}
		err := cc.call(context.Background(), c, p.addr, sid.ID)
		if !errors.Is(err, ErrConnectionLost) || errors.Is(err, ErrUnreachable) {
			t.Errorf("%s: %v, want ErrConnectionLost", cc.name, err)
		}
	}
	// A complete but invalid answer stays a protocol error.
	q := newScriptedPeer(t, sid, func(_ *scriptedPeer, c net.Conn, req *http.Request) bool {
		readBody(c, req)
		return writeAnswer(c, 200, `{"status":`)
	})
	_, err := c.Offer(context.Background(), q.addr, sid.ID, &protocol.Offer{TransferID: protocol.NewID()})
	if err == nil || errors.Is(err, ErrConnectionLost) || errors.Is(err, ErrUnreachable) || !strings.Contains(err.Error(), "unexpected answer") {
		t.Errorf("invalid answer: %v", err)
	}
}

// The caller's deadline passing while the device holds the request (a long-poll) is
// a lost connection as well, and still recognisable as a timeout.
func TestDeadlineAfterRequestWritten(t *testing.T) {
	sid, cid := newIdentity(t), newIdentity(t)
	p := newScriptedPeer(t, sid, func(p *scriptedPeer, c net.Conn, req *http.Request) bool {
		readBody(c, req)
		io.Copy(io.Discard, c) // hang until the client gives up
		return false
	})
	c := NewClient(cid)
	defer c.CloseIdle()
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_, err := c.Offer(ctx, p.addr, sid.ID, &protocol.Offer{TransferID: protocol.NewID()})
	if !errors.Is(err, ErrConnectionLost) || !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrUnreachable) {
		t.Errorf("Offer past its deadline: %v", err)
	}
}

// Failures before the request is completely written stay ErrUnreachable for every
// call: refused connections, a device that hangs up before the TLS handshake and one
// that hangs up without reading a large body.
func TestUnreachableBeforeRequestWritten(t *testing.T) {
	sid, cid := newIdentity(t), newIdentity(t)
	c := NewClient(cid)
	defer c.CloseIdle()

	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	refused := ln.Addr().String()
	ln.Close()

	hangUp, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer hangUp.Close()
	go func() {
		for {
			conn, err := hangUp.Accept()
			if err != nil {
				return
			}
			conn.Close()
		}
	}()

	for _, addr := range []string{refused, hangUp.Addr().String()} {
		for _, cc := range clientCalls() {
			err := cc.call(context.Background(), c, addr, sid.ID)
			if !errors.Is(err, ErrUnreachable) || errors.Is(err, ErrConnectionLost) {
				t.Errorf("%s at %s: %v, want ErrUnreachable", cc.name, addr, err)
			}
		}
	}

	// A device that closes the connection right after the headers of a body much
	// larger than the socket buffers: writing the body fails.
	p := newScriptedPeer(t, sid, func(*scriptedPeer, net.Conn, *http.Request) bool { return false })
	big := &protocol.Offer{TransferID: protocol.NewID(), Kind: protocol.KindText, Text: strings.Repeat("x", 48<<20)}
	if _, err := c.Offer(context.Background(), p.addr, sid.ID, big); !errors.Is(err, ErrUnreachable) || errors.Is(err, ErrConnectionLost) {
		t.Errorf("Offer whose body could not be written: %v, want ErrUnreachable", err)
	}
}

// Identity problems stay ErrIdentityMismatch for every call.
func TestIdentityMismatchForEveryCall(t *testing.T) {
	e := newEnv(t)
	for _, cc := range clientCalls() {
		err := cc.call(context.Background(), e.c, e.addr, e.client.ID) // pinned to the wrong device
		if !errors.Is(err, ErrIdentityMismatch) || errors.Is(err, ErrConnectionLost) || errors.Is(err, ErrUnreachable) {
			t.Errorf("%s: %v, want ErrIdentityMismatch", cc.name, err)
		}
	}
}

// net/http retries an idempotent request on a new connection when a kept-alive one
// turns out to be dead; the outcome is classified by the last attempt. Here the retry
// cannot connect, so a GET is ErrUnreachable, while a DELETE (not retried) is
// ErrConnectionLost.
func TestRetriedRequestClassifiedByLastAttempt(t *testing.T) {
	for _, tc := range []struct {
		name string
		call func(c *Client, addr string, sid *identity.Identity) error
		want error
	}{
		{"Status", func(c *Client, addr string, sid *identity.Identity) error {
			_, err := c.Status(context.Background(), addr, sid.ID, protocol.NewID())
			return err
		}, ErrUnreachable},
		{"Cancel", func(c *Client, addr string, sid *identity.Identity) error {
			return c.Cancel(context.Background(), addr, sid.ID, protocol.NewID())
		}, ErrConnectionLost},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sid, cid := newIdentity(t), newIdentity(t)
			var n atomic.Int32
			p := newScriptedPeer(t, sid, func(p *scriptedPeer, c net.Conn, req *http.Request) bool {
				readBody(c, req)
				if n.Add(1) == 1 {
					return writeAnswer(c, 200, `{"status":"done","done_bytes":0}`)
				}
				p.stopListening() // a retry cannot connect any more
				return false
			})
			c := NewClient(cid)
			defer c.CloseIdle()
			if _, err := c.Status(context.Background(), p.addr, sid.ID, protocol.NewID()); err != nil {
				t.Fatalf("first request: %v", err)
			}
			err := tc.call(c, p.addr, sid)
			other := ErrConnectionLost
			if tc.want == ErrConnectionLost {
				other = ErrUnreachable
			}
			if !errors.Is(err, tc.want) || errors.Is(err, other) {
				t.Errorf("%v, want %v", err, tc.want)
			}
		})
	}
}
