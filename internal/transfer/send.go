package transfer

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"chimeralink/internal/fsutil"
	"chimeralink/internal/peer"
	"chimeralink/internal/protocol"
)

// errTextTooLong is returned by SendText for text above protocol.MaxTextBytes.
var errTextTooLong = fmt.Errorf("text is too long (at most %d bytes)", protocol.MaxTextBytes)

// sendFailure is a reason the upload body itself produced (local file problems,
// browser upload stopped); it takes precedence over the receiver's view.
type sendFailure struct{ reason string }

func (f *sendFailure) Error() string { return f.reason }

// sendSpec describes what a new outgoing transfer sends.
type sendSpec struct {
	kind    protocol.TransferKind
	paths   []string             // SendPaths: walked while preparing
	files   []protocol.FileEntry // SendBrowser: manifest from the UI
	total   int64
	text    string
	browser bool
}

// ---- outgoing ----

// SendPaths starts sending local files/folders to an online device and returns the
// new transfer ID immediately (work continues in the background). Returns
// ErrUnknownPeer if Lookup fails, ErrNothingToSend for an empty path list.
func (m *Manager) SendPaths(peerID string, paths []string) (string, error) {
	clean := slices.DeleteFunc(slices.Clone(paths), func(p string) bool { return p == "" })
	if len(clean) == 0 {
		return "", ErrNothingToSend
	}
	return m.startSend(peerID, sendSpec{kind: protocol.KindFiles, paths: clean})
}

// SendText starts a text transfer (≤ protocol.MaxTextBytes, non-empty after trimming).
// Invalid UTF-8 is replaced by U+FFFD; surrounding whitespace is preserved.
func (m *Manager) SendText(peerID string, text string) (string, error) {
	text = strings.ToValidUTF8(text, "�")
	if strings.TrimSpace(text) == "" {
		return "", ErrNothingToSend
	}
	if len(text) > protocol.MaxTextBytes {
		return "", errTextTooLong
	}
	return m.startSend(peerID, sendSpec{kind: protocol.KindText, text: text})
}

// SendBrowser starts a transfer whose manifest comes from the UI (drag & drop in a
// browser window) and whose bytes arrive later through SupplyBrowserFile. Entries are
// validated like an incoming offer (ValidateRelPath, sizes ≥ 0, dirs size 0).
func (m *Manager) SendBrowser(peerID string, files []protocol.FileEntry) (string, error) {
	if len(files) == 0 {
		return "", ErrNothingToSend
	}
	total, err := validateManifest(files)
	if err != nil {
		return "", fmt.Errorf("invalid file list: %w", err)
	}
	return m.startSend(peerID, sendSpec{kind: protocol.KindFiles, files: slices.Clone(files), total: total, browser: true})
}

// startSend registers a new outgoing transfer and starts its goroutine.
func (m *Manager) startSend(peerID string, spec sendSpec) (string, error) {
	if m.opts.Client == nil {
		return "", errors.New("transfer: no peer client configured")
	}
	if m.opts.Lookup == nil {
		return "", ErrUnknownPeer
	}
	info, addrs, ok := m.opts.Lookup(peerID)
	if !ok || len(addrs) == 0 || !protocol.ValidDeviceID(peerID) {
		return "", ErrUnknownPeer
	}
	x := newXfer(protocol.NewID(), Outgoing, spec.kind, peerRefOf(peerID, info))
	x.browser = spec.browser
	x.state = StateWaiting
	switch {
	case spec.kind == protocol.KindText:
		x.text = spec.text
		x.totalBytes = int64(len(spec.text))
	case spec.browser:
		x.files = spec.files
		x.setItems(summarize(spec.files))
		x.fileCount = countFiles(spec.files)
		x.totalBytes = spec.total
		x.slots = make(map[int]chan *supply)
		x.supplied = make(map[int]bool)
	default:
		x.state = StatePreparing
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return "", errClosed
	}
	x.ctx, x.cancel = context.WithCancel(m.baseCtx)
	m.transfers[x.id] = x
	m.publishLocked(x, "", false)
	m.wg.Add(1)
	m.mu.Unlock()
	go m.runSend(x, spec.paths, slices.Clone(addrs))
	return x.id, nil
}

// runSend drives an outgoing transfer: preparing → waiting → transferring → done.
// The transfer is terminal when it returns; its manifest is then dropped.
func (m *Manager) runSend(x *xfer, paths, addrs []string) {
	defer m.wg.Done()
	defer m.dropManifest(x)
	if paths != nil && !m.prepare(x, paths) {
		return
	}
	addr, token, ok := m.offer(x, addrs)
	if !ok {
		return
	}
	if x.kind == protocol.KindText {
		m.finish(x, StateDone, "")
		return
	}
	m.upload(x, addr, token)
}

// prepare walks the local sources and moves the transfer to waiting.
func (m *Manager) prepare(x *xfer, paths []string) bool {
	sources, err := fsutil.CollectSources(paths)
	if err != nil {
		m.logf("transfer: %s: collecting files: %v", x.id, err)
		m.finish(x, StateFailed, collectReason(err))
		return false
	}
	files := make([]protocol.FileEntry, len(sources))
	var total int64
	for i, s := range sources {
		files[i] = s.Entry
		total += s.Entry.Size
	}
	items := fsutil.Summarize(files)
	m.mu.Lock()
	defer m.mu.Unlock()
	if x.state.Terminal() {
		return false // cancelled while preparing
	}
	x.files, x.sources = files, sources
	x.setItems(items)
	x.fileCount, x.totalBytes = countFiles(files), total
	m.transitionLocked(x, StateWaiting, "")
	return true
}

// offer sends the offer to the peer's addresses in order and handles the answer. It
// returns the address and upload token when the receiver accepted.
//
// It moves on to the next address only when an address could not take the offer:
// unreachable (the request was not delivered), or another device's key answered
// there (a stale or spoofed address; the security failure is reported only if no
// address presented the expected key). Once a connection is lost after the whole
// offer was sent (peer.ErrConnectionLost) the receiver may already show it, so the
// offer is never sent again elsewhere: the transfer fails and the receiver is told
// to take its prompt away (DELETE, through any known address).
//
// While an address holds the offer, its verification code is set up there
// (sendVerifiedOffer); when that fails the offer is taken back the same way. Once the
// receiver at an address took part in that (it gave its verification commitment), it
// knows the transfer, whatever happens to the offer's own request: the transfer is
// bound to that address and fails like a lost connection if the offer doesn't get its
// answer there. Moving on would give a device that sees the sender's nonce at one
// address, or learns the code there, a second try at another. Once the code shows, the
// decision must come within decisionWait; otherwise the offer is taken back and the
// transfer ends like an unanswered offer ("No response from NAME").
func (m *Manager) offer(x *xfer, addrs []string) (addr, token string, ok bool) {
	if _, fresh, found := m.opts.Lookup(x.peer.ID); found && len(fresh) > 0 {
		addrs = fresh // the device may have moved while we were preparing
	}
	offer := &protocol.Offer{
		TransferID: x.id, Sender: m.self(), Kind: x.kind,
		Files: x.files, TotalSize: x.totalBytes, Text: x.text,
	}
	ctx, cancel := context.WithTimeout(x.ctx, m.offerTimeout)
	defer cancel()
	var lastErr error
	lostAt := ""      // the address whose connection was lost after the offer was sent
	mismatch := false // some address answered with another device's key
loop:
	for _, a := range addrs {
		m.mu.Lock()
		if x.state.Terminal() {
			m.mu.Unlock()
			return "", "", false
		}
		x.addr, x.offerSent = a, true
		m.mu.Unlock()
		resp, v, err := m.sendVerifiedOffer(ctx, a, x, offer)
		switch v {
		case verifyFailed:
			m.finish(x, StateFailed, reasonVerifySetup(x.peer.Name))
			m.notifyCancel(x, m.cancelTimeout, a)
			return "", "", false
		case verifyUnanswered:
			m.logf("transfer: %s: no decision from %s within %v of showing the verification code; taking the offer back",
				x.id, a, m.decisionWait)
			m.finish(x, StateDeclined, reasonNoResponse(x.peer.Name))
			m.notifyCancel(x, m.cancelTimeout, a)
			return "", "", false
		}
		if err == nil {
			token, ok := m.offerAnswer(x, a, resp)
			return a, token, ok
		}
		if x.ctx.Err() != nil {
			return "", "", false // cancelled by the user or Close
		}
		lastErr = err
		m.logf("transfer: %s: offer to %s: %v", x.id, a, err)
		switch {
		case ctx.Err() != nil:
			break loop
		case v != verifyNone:
			m.logf("transfer: %s: %s took part in the verification; not offering it elsewhere", x.id, a)
			lostAt = a
			break loop
		case errors.Is(err, peer.ErrConnectionLost):
			lostAt = a
			break loop
		case errors.Is(err, peer.ErrIdentityMismatch):
			mismatch = true // try the next address
		case !errors.Is(err, peer.ErrUnreachable):
			break loop
		}
	}
	name := x.peer.Name
	switch {
	case ctx.Err() != nil:
		m.finish(x, StateDeclined, reasonNoResponse(name))
	case lostAt != "":
		m.finish(x, StateFailed, reasonConnectionLost(name))
		m.notifyCancel(x, lostCancelTimeout, append([]string{lostAt}, addrs...)...)
	case mismatch && (errors.Is(lastErr, peer.ErrUnreachable) || errors.Is(lastErr, peer.ErrIdentityMismatch)):
		m.finish(x, StateFailed, reasonSecurity(name))
	case lastErr == nil || errors.Is(lastErr, peer.ErrUnreachable):
		m.finish(x, StateFailed, reasonUnreachable(name))
	default:
		m.finish(x, StateFailed, reasonRejected(name))
	}
	return "", "", false
}

// sendOffer posts the offer to one address (Client.Offer, or the test hook).
func (m *Manager) sendOffer(ctx context.Context, addr, expectedID string, offer *protocol.Offer) (protocol.OfferResponse, error) {
	if m.offerFn != nil {
		return m.offerFn(ctx, addr, expectedID, offer)
	}
	return m.opts.Client.Offer(ctx, addr, expectedID, offer)
}

// verifyState is how far the verification code of an offer got with the receiver at
// one address.
type verifyState int32

const (
	verifyNone       verifyState = iota // the receiver gave no verification commitment
	verifyEngaged                       // it gave one: it knows the transfer
	verifyDone                          // the code is set up (and shown while waiting)
	verifyFailed                        // it couldn't be set up; the long-poll was abandoned
	verifyUnanswered                    // the code showed, but no decision came within decisionWait; the long-poll was abandoned
)

// sendVerifiedOffer posts the offer to addr and waits for the answer (the long-poll),
// meanwhile setting up the transfer's verification code with the receiver there
// (verifyOffer), and reports how far that got. An answer always wins. When the code
// couldn't be set up before an answer came, v is verifyFailed; when the code showed but
// no answer came within decisionWait of that moment, v is verifyUnanswered. In both
// cases the long-poll was abandoned (err is its error), and the caller ends the
// transfer and takes the offer back. Offers without a code wait as long as ctx allows.
func (m *Manager) sendVerifiedOffer(ctx context.Context, addr string, x *xfer, offer *protocol.Offer) (resp protocol.OfferResponse, v verifyState, err error) {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	var state atomic.Int32 // a verifyState
	verified := make(chan struct{})
	go func() {
		defer close(verified)
		if !m.verifyOffer(ctx, x, addr, &state) {
			if ctx.Err() == nil {
				state.Store(int32(verifyFailed))
				stop() // abandon the long-poll
			}
			return
		}
		// The code shows: the receiver showed its prompt, and started its decision
		// timeout, before it completed the code.
		if verifyState(state.Load()) == verifyDone && sleepCtx(ctx, m.decisionWait) {
			state.Store(int32(verifyUnanswered))
			stop() // abandon the long-poll
		}
	}()
	resp, err = m.sendOffer(ctx, addr, x.peer.ID, offer)
	stop()
	<-verified
	switch v = verifyState(state.Load()); {
	case err != nil:
	case v == verifyFailed:
		v = verifyEngaged // the answer came first: it decides
	case v == verifyUnanswered:
		v = verifyDone // likewise
	}
	return resp, v, err
}

// verifyOffer sets up the verification code of x with the receiver at addr while the
// offer waits for its answer there (ctx ends with that wait), and keeps state up to
// date. It asks for the receiver's verification commitment (GET status: at once, then
// after sasPollFirst, waiting up to sasPollMax between tries) until the receiver gives
// one, which it does only for an offer that its user decides on; then it reveals a new
// nonce of this device (revealNonce), checks the receiver's nonce that comes back
// against the commitment and publishes the code (protocol.SASCode of this device, the
// receiver's pinned ID and both nonces) on x while it waits, unless x already shows
// one. No code when the offer is answered first (accepted at once, declined or busy).
// It returns false when the code couldn't be set up: the commitment is malformed, the
// reveal was refused or couldn't be delivered, or the receiver's nonce doesn't match
// its commitment.
func (m *Manager) verifyOffer(ctx context.Context, x *xfer, addr string, state *atomic.Int32) bool {
	commit := ""
	for wait := sasPollFirst; commit == ""; wait = min(2*wait, sasPollMax) {
		sctx, cancel := context.WithTimeout(ctx, m.statusTimeout)
		st, err := m.opts.Client.Status(sctx, addr, x.peer.ID, x.id)
		cancel()
		if err == nil && st.SASCommit != "" {
			commit = st.SASCommit
		} else if !sleepCtx(ctx, wait) {
			return true // answered without a code
		}
	}
	state.Store(int32(verifyEngaged)) // from now on the transfer stays at addr
	if !protocol.ValidSASValue(commit) {
		m.logf("transfer: %s: the receiver's verification commitment is malformed", x.id)
		return false
	}
	ours := protocol.NewSASNonce() // revealed to this receiver's commitment only
	theirs, err := m.revealNonce(ctx, x, addr, commit, ours)
	if err != nil {
		if ctx.Err() != nil {
			return true // answered meanwhile: the answer decides
		}
		m.logf("transfer: %s: revealing the verification nonce to %s: %v", x.id, addr, err)
		return false
	}
	if !protocol.ValidSASValue(theirs) ||
		subtle.ConstantTimeCompare([]byte(protocol.SASCommitment(theirs)), []byte(commit)) != 1 {
		m.logf("transfer: %s: the receiver's verification nonce doesn't match its commitment", x.id)
		return false
	}
	code := protocol.SASCode(m.selfID, x.peer.ID, ours, theirs)
	m.mu.Lock()
	if x.state == StateWaiting && x.verifyCode == "" {
		x.verifyCode = code
		x.updatedAt = time.Now()
		m.publishLocked(x, x.state, false)
	}
	m.mu.Unlock()
	state.Store(int32(verifyDone))
	return true
}

// revealNonce reveals this device's verification nonce ours for x to the receiver at
// addr, whose verification commitment is commit (POST …/sas), and returns the
// receiver's nonce from its answer. It never sends another nonce, nor this one to
// another address, and gives up after verifyTimeout:
//   - a reveal that was not completely written (peer.ErrUnreachable) is sent again;
//   - after any other failure the transfer's status tells what happened
//     (revealOutcome). Once the prompt shows, it carries the receiver's nonce: the
//     reveal got there and only its answer was lost (or the receiver says it took a
//     nonce already), and that nonce is the answer. While the receiver still waits for
//     a nonce to commit, a reveal whose connection broke (peer.ErrConnectionLost) or
//     that the receiver couldn't read to its end (peer.ErrIncompleteRequest) did not
//     get there, and it is sent again. Anything else ends the verification.
//
// Sending the same nonce to the same receiver again tells it nothing new, and the
// nonce that comes back is still checked against commit.
func (m *Manager) revealNonce(ctx context.Context, x *xfer, addr, commit, ours string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, m.verifyTimeout)
	defer cancel()
	for wait := sasPollFirst; ; wait = min(2*wait, sasPollMax) {
		rctx, rcancel := context.WithTimeout(ctx, m.statusTimeout)
		theirs, err := m.opts.Client.RevealSAS(rctx, addr, x.peer.ID, x.id, ours)
		rcancel()
		if err == nil {
			return theirs, nil
		}
		if !errors.Is(err, peer.ErrUnreachable) {
			theirs, waiting := m.revealOutcome(ctx, x, addr, commit)
			if theirs != "" {
				return theirs, nil
			}
			lost := errors.Is(err, peer.ErrConnectionLost) || errors.Is(err, peer.ErrIncompleteRequest)
			if !waiting || !lost {
				return "", err
			}
		}
		if !sleepCtx(ctx, wait) {
			return "", err
		}
	}
}

// revealOutcome asks the receiver at addr for the status of x after a reveal of this
// device's verification nonce failed, again while the question fails on the way.
// theirs is the receiver's nonce once its prompt shows (the reveal got there); waiting
// is true while the receiver still waits for a nonce to its commitment commit (it
// didn't).
func (m *Manager) revealOutcome(ctx context.Context, x *xfer, addr, commit string) (theirs string, waiting bool) {
	for wait := sasPollFirst; ; wait = min(2*wait, sasPollMax) {
		sctx, cancel := context.WithTimeout(ctx, m.statusTimeout)
		st, err := m.opts.Client.Status(sctx, addr, x.peer.ID, x.id)
		cancel()
		switch {
		case err == nil:
			waiting = st.Status == protocol.StatusPending && st.SASNonce == "" && st.SASCommit == commit
			return st.SASNonce, waiting
		case !retryable(err) || !sleepCtx(ctx, wait):
			return "", false
		}
	}
}

// offerAnswer applies the receiver's decision (received from addr); ok means
// accepted.
func (m *Manager) offerAnswer(x *xfer, addr string, resp protocol.OfferResponse) (string, bool) {
	name := x.peer.Name
	reason := cleanReason(resp.Reason)
	or := func(def string) string {
		if reason != "" {
			return reason
		}
		return def
	}
	switch resp.Status {
	case protocol.StatusAccepted:
		if x.kind == protocol.KindFiles && !validToken(resp.Token) {
			m.logf("transfer: %s: receiver accepted without a usable token", x.id)
			m.finish(x, StateFailed, reasonRejected(name))
			return "", false
		}
		return resp.Token, true
	case protocol.StatusDeclined, protocol.StatusBusy:
		if reason == reasonVerifyFailed || reason == reasonVerifyTimeout {
			// The receiver couldn't check the verification code (this device's nonce
			// didn't arrive in time, or didn't match).
			m.finish(x, StateFailed, reasonVerifySetup(name))
			break
		}
		// Without a reason the receiver could not take the offer right now (a busy
		// peer server answers {"status":"busy"} without reading it).
		m.finish(x, StateDeclined, or(reasonBusy(name)))
	case protocol.StatusTimeout:
		m.finish(x, StateDeclined, reasonNoResponse(name))
	case protocol.StatusCancelled:
		m.finish(x, StateCancelled, or(reasonCancelledBy(name)))
	default:
		if reason == duplicateIDReason {
			// An earlier attempt of this offer reached the receiver through a
			// connection that was lost (an older sender re-offers it elsewhere):
			// nothing is wrong with either device. Take that prompt away too.
			m.logf("transfer: %s: the receiver already knows this transfer", x.id)
			m.finish(x, StateFailed, reasonConnectionLost(name))
			m.notifyCancel(x, lostCancelTimeout, addr)
			return "", false
		}
		m.logf("transfer: %s: receiver rejected the offer: %s %q", x.id, resp.Status, reason)
		m.finish(x, StateFailed, reasonRejected(name))
	}
	return "", false
}

func validToken(t string) bool {
	if t == "" || len(t) > 256 {
		return false
	}
	for i := 0; i < len(t); i++ {
		c := t[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// upload streams the files and records the outcome.
//
// The request runs under its own context rather than x.ctx: when the user cancels,
// the body stops sending at once, but the stream is closed only after the receiver
// was told (see cancelUpload), so the receiver records "Cancelled by <us>" instead
// of a broken transfer. Close still tears the stream down at once.
func (m *Manager) upload(x *xfer, addr, token string) {
	reqCtx, stop := context.WithCancel(m.baseCtx)
	defer stop()
	m.mu.Lock()
	if !m.transitionLocked(x, StateTransferring, "") {
		m.mu.Unlock()
		return
	}
	x.stopUpload = stop // while the request runs, Cancel goes through cancelUpload
	m.mu.Unlock()
	stopTicker := m.startTicker(x)
	defer stopTicker()

	body := newSendBody(reqCtx, m, x)
	resp, err := m.opts.Client.Upload(reqCtx, addr, x.peer.ID, x.id, token, body, x.totalBytes)
	m.mu.Lock()
	x.stopUpload = nil // from now on Cancel tells the receiver itself
	m.mu.Unlock()
	starved := body.waiting.Load() // the body was still waiting for the app window
	body.release()
	if x.ctx.Err() != nil {
		return // cancelled by the user or Close; the state is already final
	}
	name := x.peer.Name
	if f := body.failure(); f != nil {
		m.finish(x, StateFailed, f.reason)
		m.notifyCancel(x, m.cancelTimeout, addr) // let the receiver clean up right away
		return
	}
	if err != nil {
		m.logf("transfer: %s: upload to %s: %v", x.id, addr, err)
		if starved {
			m.finish(x, StateFailed, reasonBrowserStopped)
			m.notifyCancel(x, m.cancelTimeout, addr)
			return
		}
		st, reason := m.receiverOutcome(x, addr, err)
		m.finish(x, st, reason)
		return
	}
	reason := cleanReason(resp.Reason)
	switch resp.Status {
	case protocol.StatusDone:
		m.finish(x, StateDone, "")
	case protocol.StatusCancelled:
		if reason == "" {
			reason = reasonCancelledBy(name)
		}
		m.finish(x, StateCancelled, reason)
	case protocol.StatusFailed:
		if reason == "" {
			reason = reasonInterrupted
		}
		m.finish(x, StateFailed, reason)
	default:
		m.logf("transfer: %s: receiver rejected the upload: %s %q", x.id, resp.Status, reason)
		m.finish(x, StateFailed, reasonInterrupted)
	}
}

// cancelUpload finishes the cancellation of a running upload, in the background:
// the body already sends nothing more (the transfer is terminal); the receiver is
// told (DELETE, at most uploadCancelWait) and only then does stop close the stream.
func (m *Manager) cancelUpload(x *xfer, addr string, stop context.CancelFunc) {
	m.mu.Lock()
	if m.closed {
		// Close is waiting for m.wg; the receiver notices the closed connection.
		m.mu.Unlock()
		stop()
		return
	}
	m.wg.Add(1)
	m.mu.Unlock()
	go func() {
		defer m.wg.Done()
		defer stop()
		ctx, cancel := context.WithTimeout(m.baseCtx, uploadCancelWait)
		defer cancel()
		m.cancelAt(ctx, x, uploadCancelWait, addr)
	}()
}

// receiverOutcome asks the receiver why an upload broke off. While the receiver
// still reports the transfer as running (it may not have noticed the broken stream
// yet, or is moving the files into place), or while the question itself fails on the
// way (a status request is safe to repeat), it asks again for up to statusTimeout.
func (m *Manager) receiverOutcome(x *xfer, addr string, uploadErr error) (State, string) {
	name := x.peer.Name
	if errors.Is(uploadErr, peer.ErrIdentityMismatch) {
		return StateFailed, reasonSecurity(name)
	}
	ctx, cancel := context.WithTimeout(m.baseCtx, m.statusTimeout)
	defer cancel()
	for {
		st, err := m.opts.Client.Status(ctx, addr, x.peer.ID, x.id)
		if err != nil {
			if retryable(err) && sleepCtx(ctx, statusPollInterval) {
				continue
			}
			m.logf("transfer: %s: status after failed upload: %v", x.id, err)
			return StateFailed, reasonInterrupted
		}
		reason := cleanReason(st.Reason)
		switch st.Status {
		case protocol.StatusCancelled:
			if reason == "" {
				reason = reasonCancelledBy(name)
			}
			return StateCancelled, reason
		case protocol.StatusFailed:
			if reason == "" {
				reason = reasonInterrupted
			}
			return StateFailed, reason
		case protocol.StatusDone:
			// Everything arrived; only the answer got lost.
			return StateDone, ""
		case protocol.StatusReceiving, protocol.StatusAccepted:
			if sleepCtx(ctx, statusPollInterval) {
				continue
			}
		}
		return StateFailed, reasonInterrupted
	}
}

// retryable reports whether a request failed on the way (the device was not
// reached, or the connection was lost before the answer) rather than being answered
// or reaching the wrong device.
func retryable(err error) bool {
	return errors.Is(err, peer.ErrUnreachable) || errors.Is(err, peer.ErrConnectionLost)
}

// sleepCtx waits for d; false if ctx ended first.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// notifyCancel tells the receiver (best effort, in the background) that an outgoing
// transfer was cancelled: see cancelAt.
func (m *Manager) notifyCancel(x *xfer, perTry time.Duration, addrs ...string) {
	if len(addrs) == 0 || addrs[0] == "" || m.opts.Client == nil {
		return
	}
	m.mu.Lock()
	if m.closed {
		// Close is waiting for m.wg; the receiver notices the closed connection.
		m.mu.Unlock()
		return
	}
	m.wg.Add(1)
	m.mu.Unlock()
	go func() {
		defer m.wg.Done()
		m.cancelAt(context.Background(), x, perTry, addrs...)
	}()
}

// cancelAt sends DELETE for x to each address in turn (each attempt at most perTry)
// until one of them was reached: a dead path must not keep the receiver's prompt up
// when the device is known at another address. Failures are only logged.
func (m *Manager) cancelAt(ctx context.Context, x *xfer, perTry time.Duration, addrs ...string) {
	var err error
	for i, a := range addrs {
		if a == "" || slices.Contains(addrs[:i], a) {
			continue
		}
		if ctx.Err() != nil {
			break
		}
		tctx, cancel := context.WithTimeout(ctx, perTry)
		err = m.opts.Client.Cancel(tctx, a, x.peer.ID, x.id)
		cancel()
		if reached := !retryable(err) && !errors.Is(err, peer.ErrIdentityMismatch); err == nil || reached {
			break // the device answered
		}
	}
	if err != nil {
		m.logf("transfer: %s: telling the receiver about the cancellation: %v", x.id, err)
	}
}

// ---- browser uploads ----

// supply is one SupplyBrowserFile call waiting for (or being read by) the upload.
type supply struct {
	r    io.Reader
	done chan error // buffered; receives the outcome exactly once
}

func (s *supply) finish(err error) {
	select {
	case s.done <- err:
	default:
	}
}

// SupplyBrowserFile provides the bytes of manifest entry index of a SendBrowser
// transfer. It blocks until the upload stream has consumed exactly that entry's Size
// bytes from body (returns nil), or until the transfer can no longer use it (declined,
// failed, cancelled, done, wrong index, duplicate) or ctx is done (returns an error).
// Entries with Dir or Size == 0 are skipped by the engine and must not be supplied.
// Supplying out of order is allowed: each call waits for its turn.
func (m *Manager) SupplyBrowserFile(ctx context.Context, transferID string, index int, body io.Reader) error {
	m.mu.Lock()
	x, ok := m.transfers[transferID]
	switch {
	case !ok:
		m.mu.Unlock()
		return ErrNotFound
	case x.dir != Outgoing || !x.browser:
		m.mu.Unlock()
		return fmt.Errorf("%w: not a browser upload", ErrBadState)
	case x.state.Terminal() || x.supplied == nil: // (its manifest may be dropped)
		m.mu.Unlock()
		return fmt.Errorf("%w: the transfer has ended", ErrBadState)
	case index < 0 || index >= len(x.files) || x.files[index].Dir || x.files[index].Size == 0:
		m.mu.Unlock()
		return fmt.Errorf("%w: entry %d takes no data", ErrBadState, index)
	case x.supplied[index]:
		m.mu.Unlock()
		return fmt.Errorf("%w: entry %d was already supplied", ErrBadState, index)
	}
	x.supplied[index] = true
	s := &supply{r: body, done: make(chan error, 1)}
	x.slotLocked(index) <- s // buffered and used once per index: never blocks
	ended := x.doneCh
	m.mu.Unlock()

	select {
	case err := <-s.done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-ended:
		select {
		case err := <-s.done:
			return err
		default:
			return fmt.Errorf("%w: the transfer has ended", ErrBadState)
		}
	}
}

// slotLocked returns the hand-over channel of a browser manifest entry. Caller
// holds Manager.mu.
func (x *xfer) slotLocked(index int) chan *supply {
	ch, ok := x.slots[index]
	if !ok {
		ch = make(chan *supply, 1)
		x.slots[index] = ch
	}
	return ch
}

// ---- upload body ----

// sendBody is the request body of an upload: the content of every non-empty file of
// the manifest, in order, exactly Size bytes each, read from local files or from
// browser supplies.
type sendBody struct {
	m       *Manager // for the slot map (guarded by m.mu) and timeouts
	x       *xfer
	ctx     context.Context
	cancel  context.CancelFunc
	waiting atomic.Bool // blocked waiting for a browser supply

	mu        sync.Mutex // held during Read
	next      int
	cur       io.Reader
	file      *os.File
	sup       *supply
	name      string
	remaining int64
	zeroReads int
	err       error // sticky
	fail      *sendFailure
}

// newSendBody returns the body of x's upload; it fails once ctx (the request's
// context) ends.
func newSendBody(ctx context.Context, m *Manager, x *xfer) *sendBody {
	ctx, cancel := context.WithCancel(ctx)
	return &sendBody{m: m, x: x, ctx: ctx, cancel: cancel}
}

// Read implements io.Reader.
func (b *sendBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for {
		if b.err != nil {
			return 0, b.err
		}
		if err := b.ctx.Err(); err != nil {
			return 0, b.stop(err)
		}
		if b.ended() {
			// Cancelled: send nothing more, but keep the stream open until the
			// upload closes it, after the receiver was told (see Manager.upload).
			<-b.ctx.Done()
			return 0, b.stop(b.ctx.Err())
		}
		if b.cur == nil {
			more, err := b.openNext()
			if err != nil {
				return 0, b.stop(err)
			}
			if !more {
				return 0, io.EOF
			}
			continue
		}
		if b.remaining == 0 {
			b.closeCurrent(nil)
			continue
		}
		if int64(len(p)) > b.remaining {
			p = p[:b.remaining]
		}
		n, err := b.cur.Read(p)
		b.remaining -= int64(n)
		b.x.doneBytes.Add(int64(n))
		switch {
		case err == io.EOF && b.remaining > 0 && n == 0:
			return 0, b.stop(&sendFailure{"“" + b.name + "” changed while sending"})
		case err != nil && err != io.EOF:
			if b.ctx.Err() != nil {
				return n, b.stop(b.ctx.Err())
			}
			if b.sup != nil {
				return n, b.stop(&sendFailure{reasonBrowserStopped})
			}
			return n, b.stop(&sendFailure{"Couldn't read “" + b.name + "”"})
		}
		if n > 0 {
			b.zeroReads = 0
			return n, nil
		}
		if b.zeroReads++; b.zeroReads > 100 {
			return 0, b.stop(&sendFailure{"Couldn't read “" + b.name + "”"})
		}
	}
}

// ended reports whether the transfer reached a terminal state.
func (b *sendBody) ended() bool {
	select {
	case <-b.x.doneCh:
		return true
	default:
		return false
	}
}

// openNext opens the next manifest entry that carries data; false at the end.
func (b *sendBody) openNext() (bool, error) {
	for b.next < len(b.x.files) {
		i := b.next
		b.next++
		e := b.x.files[i]
		if e.Dir || e.Size == 0 {
			continue
		}
		b.name = cleanText(path.Base(e.Path), 80)
		b.remaining = e.Size
		b.zeroReads = 0
		if b.x.browser {
			s, err := b.waitSupply(i)
			if err != nil {
				return false, err
			}
			b.sup, b.cur = s, s.r
			return true, nil
		}
		f, err := os.Open(b.x.sources[i].AbsPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return false, &sendFailure{"“" + b.name + "” is no longer available"}
			}
			return false, &sendFailure{"Couldn't read “" + b.name + "”"}
		}
		b.file, b.cur = f, f
		return true, nil
	}
	return false, nil
}

// waitSupply waits (at most supplyTimeout) for the UI to supply entry i.
func (b *sendBody) waitSupply(i int) (*supply, error) {
	b.m.mu.Lock()
	ch := b.x.slotLocked(i)
	b.m.mu.Unlock()
	b.waiting.Store(true)
	defer b.waiting.Store(false)
	t := time.NewTimer(b.m.supplyTimeout)
	defer t.Stop()
	select {
	case s := <-ch:
		return s, nil
	case <-t.C:
		return nil, &sendFailure{reasonBrowserStopped}
	case <-b.ctx.Done():
		return nil, b.ctx.Err()
	}
}

// closeCurrent finishes the current entry; a browser supplier learns the outcome.
func (b *sendBody) closeCurrent(err error) {
	if b.file != nil {
		b.file.Close()
		b.file = nil
	}
	if b.sup != nil {
		b.sup.finish(err)
		b.sup = nil
	}
	b.cur = nil
}

// stop makes err sticky, records a sendFailure and releases the current entry.
func (b *sendBody) stop(err error) error {
	if f, ok := errors.AsType[*sendFailure](err); ok && b.fail == nil {
		b.fail = f
	}
	b.err = err
	b.closeCurrent(err)
	return err
}

// Close is called by the HTTP transport, possibly concurrently with a blocked Read;
// it only cancels, so it never blocks.
func (b *sendBody) Close() error {
	b.cancel()
	return nil
}

// release stops the body after the upload returned and closes any open file.
func (b *sendBody) release() {
	b.cancel()
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err == nil {
		b.err = context.Canceled
	}
	b.closeCurrent(errors.New("upload ended"))
}

// failure returns the local reason that stopped the body, if any.
func (b *sendBody) failure() *sendFailure {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.fail
}
