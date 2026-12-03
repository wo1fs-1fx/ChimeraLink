package transfer

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"chimeralink/internal/fsutil"
	"chimeralink/internal/identity"
	"chimeralink/internal/protocol"
)

// ---- peer.Handler (incoming side) ----

// HandleOffer implements peer.Handler.
//
// Status codes: 200 for every decision (accepted, declined, busy, timeout,
// cancelled), 400 for an invalid offer, 403 when offer.sender.id is not the
// authenticated caller, 409 for a transfer ID that is already known (reason
// duplicateIDReason).
//
// An offer that is accepted at once (a trusted sender, auto-accept on) has no
// verification code. One that the user will decide on first waits, unpublished, for
// its sender's verification nonce (Manager.verifying, HandleStatus, HandleSAS,
// awaitVerification); only then does it show as a prompt carrying its code.
//
// Options.OnPeerContact learns about the sender only once the offer was admitted
// (it shows as a prompt or was accepted).
func (m *Manager) HandleOffer(ctx context.Context, senderID, remoteAddr string, offer *protocol.Offer) (int, protocol.OfferResponse) {
	if offer == nil {
		return http.StatusBadRequest, offerError("invalid offer: empty")
	}
	if !m.enterHandler() {
		return http.StatusOK, protocol.OfferResponse{Status: protocol.StatusBusy, Reason: reasonBusy(m.selfName())}
	}
	defer m.wg.Done()
	if offer.Sender.ID != senderID {
		m.logf("transfer: offer from %s claims sender %.16q; rejected", senderID, offer.Sender.ID)
		return http.StatusForbidden, offerError("sender ID does not match the client certificate")
	}
	if err := validateOffer(offer); err != nil {
		m.logf("transfer: invalid offer from %s: %v", senderID, err)
		return http.StatusBadRequest, offerError("invalid offer: " + err.Error())
	}
	sender := cleanDeviceInfo(offer.Sender)
	selfName := m.selfName()
	trusted, auto, resp, ok := m.receivePolicy(offer, senderID, selfName)
	if !ok {
		m.logf("transfer: offer %s from %s %s: %s", offer.TransferID, sender.Name, resp.Status, resp.Reason)
		return http.StatusOK, resp
	}

	x := newXfer(offer.TransferID, Incoming, offer.Kind, peerRefOf(senderID, sender))
	x.peerInfo = sender
	x.trusted = trusted
	x.autoAccepted = auto
	x.keepExec = auto // accepted now, from a trusted sender
	x.decided = make(chan struct{})
	if offer.Kind == protocol.KindText {
		x.text = offer.Text
		x.totalBytes = int64(len(offer.Text))
	} else {
		x.files = offer.Files
		x.cost = manifestCost(offer.Files)
		x.setItems(summarize(offer.Files))
		x.fileCount = countFiles(offer.Files)
		x.totalBytes = offer.TotalSize
	}
	if !auto {
		// The user decides, comparing the verification code: the sender gets this
		// device's commitment first, and the nonce itself only once the prompt shows.
		x.sasNonce = protocol.NewSASNonce()
		x.sasCommit = protocol.SASCommitment(x.sasNonce)
		x.verified = make(chan struct{})
	}

	m.mu.Lock()
	if code, resp, ok := m.admitLocked(x, auto, selfName); !ok {
		m.mu.Unlock()
		return code, resp
	}
	if !auto {
		x.state = StatePending
		m.mu.Unlock()
		if code, resp, ok := m.awaitVerification(ctx, x, selfName); !ok {
			return code, resp
		}
		m.peerContact(sender, remoteAddr)
		m.logf("transfer: offer %s from %s waiting for a decision", x.id, sender.Name)
		return m.awaitDecision(ctx, x, selfName)
	}
	// Trusted and auto-accepted: publish directly in the accepted state.
	terminal := false
	if x.kind == protocol.KindText {
		now := time.Now()
		x.state = StateDone
		x.finishedAt = &now
		x.doneBytes.Store(x.totalBytes)
		close(x.doneCh)
		close(x.decided)
		terminal = true
	} else {
		x.state = StateTransferring
		m.acceptFilesLocked(x)
	}
	m.publishLocked(x, "", false)
	token := x.token
	m.mu.Unlock()
	if terminal {
		m.afterTerminal()
	}
	m.peerContact(sender, remoteAddr)
	m.logf("transfer: offer %s from %s auto-accepted", x.id, sender.Name)
	return http.StatusOK, protocol.OfferResponse{Status: protocol.StatusAccepted, Token: token}
}

// peerContact tells the app (Options.OnPeerContact) about the sender of an offer that
// was admitted. Must be called without m.mu held.
func (m *Manager) peerContact(sender protocol.DeviceInfo, remoteAddr string) {
	if cb := m.opts.OnPeerContact; cb != nil {
		cb(sender, hostOf(remoteAddr))
	}
}

// PrecheckOffer implements peer.OfferPrechecker. The peer server calls it before it
// reads an offer body, so an offer that would be turned down anyway is answered at
// once and never read or decoded: declined when this device does not receive (or
// only from trusted devices and senderID is not one), busy while the manager shuts
// down, while the prompts of the sender's class (trusted or not; see maxPending) are
// full, or, for an untrusted sender, while undecided offers from untrusted devices
// hold so much manifest that size more bytes would exceed the budget (size is the
// body's declared length, which stands in for the manifest's cost; -1 if unknown).
// Offers that will be accepted automatically are never busy here. The answers carry
// the reasons HandleOffer gives; HandleOffer checks everything again once the offer
// is decoded. Cheap and safe for concurrent use.
func (m *Manager) PrecheckOffer(senderID, remoteAddr string, size int64) (protocol.OfferResponse, bool) {
	status, reason := m.precheck(senderID, size)
	if reason == nil {
		return protocol.OfferResponse{}, true
	}
	resp := protocol.OfferResponse{Status: status, Reason: reason(m.selfName())}
	m.logPrecheck(senderID, remoteAddr, resp)
	return resp, false
}

// precheck returns the status and reason (nil: none) with which PrecheckOffer turns
// an offer down. It takes m.mu itself.
func (m *Manager) precheck(senderID string, size int64) (protocol.Status, func(selfName string) string) {
	p := m.opts.Policy
	if p == nil {
		return protocol.StatusDeclined, reasonNotReceiving
	}
	mode, trusted := p.ReceiveMode(), p.IsTrusted(senderID)
	switch {
	case mode == protocol.ReceiveOff || !mode.Valid():
		return protocol.StatusDeclined, reasonNotReceiving
	case mode == protocol.ReceiveTrusted && !trusted:
		return protocol.StatusDeclined, reasonTrustedOnly
	}
	auto := trusted && p.AutoAcceptTrusted()
	m.mu.Lock()
	busy := m.closed || !auto && !m.roomLocked(trusted, senderID, 0, max(size, 0))
	m.mu.Unlock()
	if busy {
		return protocol.StatusBusy, reasonBusy
	}
	return "", nil
}

// logPrecheck notes, at most once per precheckLogInterval (offers can arrive in
// floods), that an offer was turned down before it was read.
func (m *Manager) logPrecheck(senderID, remoteAddr string, resp protocol.OfferResponse) {
	now := time.Now().UnixNano()
	last := m.lastPrecheckLog.Load()
	if last != 0 && now-last < int64(precheckLogInterval) || !m.lastPrecheckLog.CompareAndSwap(last, now) {
		return
	}
	m.logf("transfer: offer from device %s at %s answered %s before it was read: %s",
		identity.ShortID(senderID), hostOf(remoteAddr), resp.Status, resp.Reason)
}

// receivePolicy applies the receive mode and the free-space check. It returns
// ok=false with the response to send when the offer is turned down.
func (m *Manager) receivePolicy(offer *protocol.Offer, senderID, selfName string) (trusted, auto bool, resp protocol.OfferResponse, ok bool) {
	p := m.opts.Policy
	if p == nil {
		return false, false, protocol.OfferResponse{Status: protocol.StatusDeclined, Reason: reasonNotReceiving(selfName)}, false
	}
	mode := p.ReceiveMode()
	trusted = p.IsTrusted(senderID)
	switch {
	case mode == protocol.ReceiveOff || !mode.Valid():
		return trusted, false, protocol.OfferResponse{Status: protocol.StatusDeclined, Reason: reasonNotReceiving(selfName)}, false
	case mode == protocol.ReceiveTrusted && !trusted:
		return trusted, false, protocol.OfferResponse{Status: protocol.StatusDeclined, Reason: reasonTrustedOnly(selfName)}, false
	}
	if offer.Kind == protocol.KindFiles {
		dir := p.DownloadDir()
		free, err := fsutil.FreeSpace(dir)
		switch {
		case err != nil:
			m.logf("transfer: free space of %s: %v", dir, err)
		case free < uint64(offer.TotalSize)+freeSpaceMargin:
			return trusted, false, protocol.OfferResponse{Status: protocol.StatusDeclined, Reason: reasonNoSpace(selfName)}, false
		}
	}
	return trusted, trusted && p.AutoAcceptTrusted(), protocol.OfferResponse{}, true
}

// duplicateIDReason is the reason of the 409 answer to an offer whose transfer ID
// is already known. The sender recognises it: it means an earlier attempt of the
// same offer reached this device through a connection that was then lost.
const duplicateIDReason = "duplicate transfer ID"

// admitLocked checks shutdown, duplicate IDs and the pending-prompt limits, and
// registers x: in transfers when it is accepted at once (auto), else in verifying.
// Caller holds m.mu.
//
// Undecided offers keep their whole manifest (it is needed if the user accepts), so
// besides the number of prompts the manifests of all pending offers from untrusted
// devices are bounded, in entries (pendingEntryBudget) and in manifestCost
// (pendingByteBudget): an untrusted offer beyond them is answered busy. Offers that
// wait for their verification nonce count as prompts (see roomLocked).
func (m *Manager) admitLocked(x *xfer, auto bool, selfName string) (int, protocol.OfferResponse, bool) {
	if m.closed {
		return http.StatusOK, protocol.OfferResponse{Status: protocol.StatusBusy, Reason: reasonBusy(selfName)}, false
	}
	if _, dup := m.transfers[x.id]; dup || m.verifying[x.id] != nil {
		return http.StatusConflict, offerError(duplicateIDReason), false
	}
	if at, ok := m.early[earlyCancel{x.peer.ID, x.id}]; ok {
		delete(m.early, earlyCancel{x.peer.ID, x.id})
		if time.Since(at) <= earlyCancelTTL {
			return http.StatusOK, protocol.OfferResponse{Status: protocol.StatusCancelled}, false
		}
	}
	if !auto && !m.roomLocked(x.trusted, x.peer.ID, len(x.files), x.cost) {
		return http.StatusOK, protocol.OfferResponse{Status: protocol.StatusBusy, Reason: reasonBusy(selfName)}, false
	}
	if auto {
		m.transfers[x.id] = x
	} else {
		m.verifying[x.id] = x
	}
	return 0, protocol.OfferResponse{}, true
}

// roomLocked reports whether one more prompt from senderID fits the pending limits of
// its class (trusted or untrusted senders, counted separately): fewer than maxPending
// prompts of the class and fewer than maxPendingPerSender of them from senderID, and,
// for an untrusted sender, room for entries more manifest entries and cost more
// manifestCost in the untrusted budgets. Offers that wait for their verification
// nonce count as prompts, and so does every prompt from an untrusted device that its
// sender took back until it would have timed out (Manager.abandoned; it counts toward
// the class, not toward its sender, and holds no manifest). Caller holds m.mu.
func (m *Manager) roomLocked(trusted bool, senderID string, entries int, cost int64) bool {
	all, fromSender, heldEntries := 0, 0, 0
	var heldCost int64
	count := func(o *xfer) {
		all++
		if o.peer.ID == senderID {
			fromSender++
		}
		heldEntries += len(o.files)
		heldCost += o.cost
	}
	for _, o := range m.transfers {
		if o.dir == Incoming && o.state == StatePending && o.trusted == trusted {
			count(o)
		}
	}
	for _, o := range m.verifying {
		if o.trusted == trusted {
			count(o)
		}
	}
	if !trusted {
		all += m.heldLocked()
	}
	switch {
	case all >= maxPending || fromSender >= maxPendingPerSender:
		return false
	case trusted:
		return true
	}
	// Subtract rather than add: cost may come from a Content-Length header.
	return entries <= m.pendingEntryBudget-heldEntries && cost <= m.pendingByteBudget-heldCost
}

// holdAbandonedLocked keeps the place of x among the untrusted prompts until it would
// have timed out (see Manager.abandoned): x is a prompt that its sender takes back
// (DELETE or hang-up) before the user decided. Caller holds m.mu.
func (m *Manager) holdAbandonedLocked(x *xfer) {
	if !m.holdAbandoned || x.trusted || !x.verifyOK || !time.Now().Before(x.decideBy) {
		return
	}
	// Every held place was a prompt that roomLocked counted, so there are never more
	// than maxPending of them.
	m.abandoned = append(m.abandoned, x.decideBy)
}

// heldLocked returns how many places abandoned prompts still hold, forgetting those
// whose time is up. Caller holds m.mu.
func (m *Manager) heldLocked() int {
	now := time.Now()
	m.abandoned = slices.DeleteFunc(m.abandoned, func(until time.Time) bool { return !now.Before(until) })
	return len(m.abandoned)
}

// earlyCancel identifies a DELETE that arrived before its offer: the authenticated
// sender (so nobody can cancel another device's offers) and the transfer ID.
type earlyCancel struct{ sender, id string }

// rememberEarlyCancelLocked remembers a DELETE for a transfer that is not known (yet),
// for earlyCancelTTL; at most maxEarlyCancels are kept (expired ones and then the
// oldest go first). Caller holds m.mu.
func (m *Manager) rememberEarlyCancelLocked(k earlyCancel) {
	now := time.Now()
	if m.early == nil {
		m.early = make(map[earlyCancel]time.Time)
	}
	var oldest earlyCancel
	var oldestAt time.Time
	for o, at := range m.early {
		switch {
		case now.Sub(at) > earlyCancelTTL:
			delete(m.early, o)
		case oldestAt.IsZero() || at.Before(oldestAt):
			oldest, oldestAt = o, at
		}
	}
	if _, ok := m.early[k]; !ok && len(m.early) >= maxEarlyCancels {
		delete(m.early, oldest)
	}
	m.early[k] = now
}

// acceptFilesLocked issues the upload token and arms the "sender never started"
// watchdog. Caller holds m.mu; x is in StateTransferring.
func (m *Manager) acceptFilesLocked(x *xfer) {
	x.token = protocol.NewID()
	x.startTimer = time.AfterFunc(m.startTimeout, func() { m.onStartTimeout(x) })
}

func (m *Manager) onStartTimeout(x *xfer) {
	m.mu.Lock()
	ok := x.state == StateTransferring && !x.uploading
	if ok {
		x.setPeerOutcome(protocol.StatusFailed, "The upload did not start in time")
		m.transitionLocked(x, StateFailed, reasonNeverStarted)
	}
	m.mu.Unlock()
	if ok {
		m.afterTerminal()
		m.logf("transfer: %s: sender never started the upload", x.id)
	}
}

// awaitVerification waits until the offer x, registered in m.verifying, ends its
// verification: its sender revealed its nonce (HandleSAS: x now shows as a prompt,
// and ok is true), or it ended unpublished: a malformed nonce, no nonce within
// verifyTimeout of its admission, the sender cancelled or hung up, or the manager
// closed. Then code and resp answer the offer.
func (m *Manager) awaitVerification(ctx context.Context, x *xfer, selfName string) (code int, resp protocol.OfferResponse, ok bool) {
	timer := time.NewTimer(m.verifyTimeout)
	defer timer.Stop()
	select {
	case <-x.verified:
	case <-timer.C:
		m.mu.Lock()
		expired := m.endVerifyLocked(x, protocol.StatusDeclined, reasonVerifyTimeout)
		m.mu.Unlock()
		if expired {
			m.logf("transfer: offer %s from %s declined: the sender didn't finish the verification within %v",
				x.id, x.peer.Name, m.verifyTimeout)
		}
	case <-ctx.Done():
		m.mu.Lock()
		m.endVerifyLocked(x, protocol.StatusCancelled, "Cancelled")
		m.mu.Unlock()
	case <-m.baseCtx.Done():
		// Close ended every offer that was waiting for its nonce.
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if x.verifyOK {
		return 0, protocol.OfferResponse{}, true
	}
	resp = protocol.OfferResponse{Status: x.respStatus, Reason: x.peerReasonLocked(selfName)}
	if resp.Status == "" {
		resp.Status = protocol.StatusDeclined
	}
	return http.StatusOK, resp, false
}

// endVerifyLocked ends the offer x while it waits for its sender's verification nonce,
// without publishing anything: it is forgotten, and the offer is answered with status
// st and reason. It reports false (and changes nothing) when x is no longer waiting
// for its nonce. Caller holds m.mu.
func (m *Manager) endVerifyLocked(x *xfer, st protocol.Status, reason string) bool {
	if m.verifying[x.id] != x {
		return false
	}
	delete(m.verifying, x.id)
	x.setPeerOutcome(st, reason)
	x.state, x.reason = StateDeclined, reason
	if st == protocol.StatusCancelled {
		x.state = StateCancelled
	}
	x.dropManifestLocked()
	x.text = ""
	close(x.verified)
	close(x.decided)
	close(x.doneCh)
	return true
}

// HandleSAS implements peer.SASHandler: the sender of an offer that waits for its
// verification nonce reveals it (having got this device's commitment from
// HandleStatus). A well-formed nonce makes the offer a prompt with its verification
// code (protocol.SASCode of the TLS-verified sender, this device, the sender's nonce
// and this device's), published like any prompt, and only then is this device's nonce
// returned for the sender; a malformed one ends the offer, declined ("The
// verification failed."), unpublished. 404 for a transfer that senderID did not offer,
// 409 for one of its transfers that does not wait for a nonce (a second reveal).
func (m *Manager) HandleSAS(senderID, transferID, nonce string) (string, int, string) {
	m.mu.Lock()
	x := m.verifying[transferID]
	if x == nil || x.peer.ID != senderID {
		t, known := m.transfers[transferID]
		known = known && t.dir == Incoming && t.peer.ID == senderID
		m.mu.Unlock()
		if known {
			return "", http.StatusConflict, "the transfer is not waiting for a verification nonce"
		}
		return "", http.StatusNotFound, "unknown transfer"
	}
	if !protocol.ValidSASValue(nonce) {
		m.endVerifyLocked(x, protocol.StatusDeclined, reasonVerifyFailed)
		m.mu.Unlock()
		m.logf("transfer: offer %s from %s declined: its verification nonce is malformed", x.id, x.peer.Name)
		return "", http.StatusBadRequest, "the verification failed"
	}
	delete(m.verifying, x.id)
	x.verifyCode = protocol.SASCode(senderID, m.selfID, nonce, x.sasNonce)
	x.verifyOK = true
	x.decideBy = time.Now().Add(m.decisionTimeout)
	m.transfers[x.id] = x
	m.publishLocked(x, "", false) // the prompt shows its code before the sender can know it
	close(x.verified)
	theirs := x.sasNonce
	m.mu.Unlock()
	return theirs, http.StatusOK, ""
}

// awaitDecision blocks until the local user decides, the decision timeout fires (at
// x.decideBy), the sender disconnects or the manager closes, and builds the offer
// response.
func (m *Manager) awaitDecision(ctx context.Context, x *xfer, selfName string) (int, protocol.OfferResponse) {
	m.mu.Lock()
	timer := time.NewTimer(time.Until(x.decideBy))
	m.mu.Unlock()
	defer timer.Stop()
	changed := false // this function made the transfer terminal
	select {
	case <-x.decided:
	case <-timer.C:
		m.mu.Lock()
		if x.state == StatePending {
			x.setPeerOutcome(protocol.StatusTimeout, reasonNoResponse(selfName))
			changed = m.transitionLocked(x, StateDeclined, reasonNoResponseSelf)
		}
		m.mu.Unlock()
	case <-ctx.Done():
		m.mu.Lock()
		if x.state == StatePending {
			x.setPeerOutcome(protocol.StatusCancelled, "Cancelled")
			changed = m.transitionLocked(x, StateCancelled, reasonCancelledBy(x.peer.Name))
			m.holdAbandonedLocked(x) // the sender hung up
		}
		m.mu.Unlock()
	case <-m.baseCtx.Done():
		// Close already cancelled every pending transfer.
	}

	m.mu.Lock()
	st, token := x.state, x.token
	resp := protocol.OfferResponse{Status: x.respStatus, Reason: x.peerReasonLocked(selfName)}
	if st == StateTransferring && ctx.Err() != nil {
		// Accepted, but the sender is gone and will never learn the token.
		x.setPeerOutcome(protocol.StatusCancelled, "Cancelled")
		changed = m.transitionLocked(x, StateCancelled, reasonCancelledBy(x.peer.Name))
		st = x.state
		resp = protocol.OfferResponse{Status: protocol.StatusCancelled}
	}
	m.mu.Unlock()
	if changed {
		m.afterTerminal()
	}
	switch st {
	case StateTransferring:
		return http.StatusOK, protocol.OfferResponse{Status: protocol.StatusAccepted, Token: token}
	case StateDone:
		return http.StatusOK, protocol.OfferResponse{Status: protocol.StatusAccepted}
	}
	if resp.Status == "" {
		resp.Status = protocol.StatusDeclined
	}
	return http.StatusOK, resp
}

// HandleStatus implements peer.Handler. Only the sender of a transfer gets its status.
// While the transfer waits for the sender's verification nonce or for the user's
// decision (pending) it carries this device's verification commitment, and once the
// prompt shows its code (the sender revealed its nonce) this device's nonce too.
func (m *Manager) HandleStatus(senderID, transferID string) (protocol.StatusResponse, bool) {
	selfName := m.selfName()
	m.mu.Lock()
	defer m.mu.Unlock()
	x, ok := m.transfers[transferID]
	if !ok {
		x, ok = m.verifying[transferID]
	}
	if !ok || x.dir != Incoming || x.peer.ID != senderID {
		return protocol.StatusResponse{}, false
	}
	resp := protocol.StatusResponse{Status: x.wireStatusLocked(), Reason: x.peerReasonLocked(selfName), DoneBytes: x.doneBytes.Load()}
	if x.state == StatePending {
		resp.SASCommit = x.sasCommit
		if x.verifyOK {
			resp.SASNonce = x.sasNonce
		}
	}
	return resp, true
}

// wireStatusLocked maps an incoming transfer's state to the peer API status.
func (x *xfer) wireStatusLocked() protocol.Status {
	switch x.state {
	case StatePending:
		return protocol.StatusPending
	case StateTransferring:
		if x.uploading {
			return protocol.StatusReceiving
		}
		return protocol.StatusAccepted
	case StateDone:
		return protocol.StatusDone
	case StateDeclined:
		return protocol.StatusDeclined
	case StateCancelled:
		return protocol.StatusCancelled
	default:
		return protocol.StatusFailed
	}
}

// HandleCancel implements peer.Handler. It returns true for any transfer the sender
// offered (cancelling it unless it already finished or is being moved into place).
//
// A DELETE can overtake its offer (the offer still waits for the peer server, or
// travels on another connection): the cancellation of an unknown transfer is
// remembered for a while, and the offer is refused when it arrives. An offer that
// still waits for its verification nonce ends unpublished; a prompt from an untrusted
// device keeps its place until it would have timed out (Manager.abandoned).
func (m *Manager) HandleCancel(senderID, transferID string) bool {
	if !m.enterHandler() {
		return false
	}
	defer m.wg.Done()
	m.mu.Lock()
	if v := m.verifying[transferID]; v != nil {
		mine := v.peer.ID == senderID
		ended := mine && m.endVerifyLocked(v, protocol.StatusCancelled, "Cancelled")
		m.mu.Unlock()
		if ended {
			m.logf("transfer: %s cancelled by the sender", transferID)
		}
		return mine
	}
	x, ok := m.transfers[transferID]
	if !ok && protocol.ValidID(transferID) {
		m.rememberEarlyCancelLocked(earlyCancel{senderID, transferID})
	}
	if !ok || x.dir != Incoming || x.peer.ID != senderID {
		m.mu.Unlock()
		return false
	}
	changed := false
	if !x.placing && !x.state.Terminal() {
		prompt := x.state == StatePending
		x.setPeerOutcome(protocol.StatusCancelled, "Cancelled")
		changed = m.transitionLocked(x, StateCancelled, reasonCancelledBy(x.peer.Name))
		if prompt {
			m.holdAbandonedLocked(x)
		}
	}
	m.mu.Unlock()
	if changed {
		m.afterTerminal()
		m.logf("transfer: %s cancelled by the sender", transferID)
	}
	return true
}

// ---- decisions & control ----

// Accept accepts a pending incoming transfer; trust also marks the sender trusted.
// Received files keep their executable bits only when the sender is trusted at this
// moment: trust is set, or the sender was trusted already.
func (m *Manager) Accept(transferID string, trust bool) error {
	m.mu.Lock()
	x, ok := m.transfers[transferID]
	m.mu.Unlock()
	if !ok {
		return ErrNotFound
	}
	keepExec := trust || m.IsTrustedSender(x.peer.ID) // the Policy is never asked under m.mu
	m.mu.Lock()
	if x.dir != Incoming || x.state != StatePending {
		m.mu.Unlock()
		return ErrBadState
	}
	terminal := x.kind == protocol.KindText
	if terminal {
		m.transitionLocked(x, StateDone, "")
	} else {
		x.keepExec = keepExec
		m.transitionLocked(x, StateTransferring, "")
		m.acceptFilesLocked(x)
	}
	info := x.peerInfo
	m.mu.Unlock()
	if terminal {
		m.afterTerminal()
	}
	if trust && m.opts.Policy != nil {
		if err := m.opts.Policy.Trust(info); err != nil {
			m.logf("transfer: trusting %s: %v", info.Name, err)
		}
	}
	return nil
}

// Decline declines a pending incoming transfer.
func (m *Manager) Decline(transferID string) error {
	m.mu.Lock()
	x, ok := m.transfers[transferID]
	if !ok {
		m.mu.Unlock()
		return ErrNotFound
	}
	if x.dir != Incoming || x.state != StatePending {
		m.mu.Unlock()
		return ErrBadState
	}
	x.setPeerOutcomeSelf(protocol.StatusDeclined, reasonDeclinedBy)
	m.transitionLocked(x, StateDeclined, "")
	m.mu.Unlock()
	m.afterTerminal()
	return nil
}

// Cancel cancels any non-terminal transfer (either direction). Outgoing: aborts the
// offer and sends a best-effort DELETE; a running upload stops sending at once,
// tells the receiver (DELETE, at most uploadCancelWait) and only then closes its
// stream, so the receiver records the cancellation rather than a broken transfer.
// Incoming pending: like Decline but state cancelled. Incoming transferring: aborts
// the upload and cleans up. Cancel itself never waits for the network.
//
// An incoming transfer whose data has completely arrived and is being moved into
// the download folder can no longer be cancelled (ErrBadState).
func (m *Manager) Cancel(transferID string) error {
	m.mu.Lock()
	x, ok := m.transfers[transferID]
	if !ok {
		m.mu.Unlock()
		return ErrNotFound
	}
	if x.state.Terminal() || x.placing {
		m.mu.Unlock()
		return ErrBadState
	}
	if x.dir == Incoming {
		x.setPeerOutcomeSelf(protocol.StatusCancelled, reasonCancelledBy)
	}
	stopUpload := x.stopUpload // an outgoing upload request is running
	notify := x.dir == Outgoing && x.offerSent
	addr := x.addr
	m.transitionLocked(x, StateCancelled, "")
	m.mu.Unlock()
	switch {
	case stopUpload != nil:
		m.cancelUpload(x, addr, stopUpload)
	case notify:
		m.notifyCancel(x, m.cancelTimeout, addr)
	}
	m.afterTerminal()
	return nil
}

// ---- validation ----

func offerError(reason string) protocol.OfferResponse {
	return protocol.OfferResponse{Status: protocol.StatusError, Reason: reason}
}

// validateOffer checks everything about an offer that does not depend on local
// settings.
func validateOffer(o *protocol.Offer) error {
	switch {
	case !protocol.ValidID(o.TransferID):
		return errors.New("transfer_id must be 32 lowercase hex characters")
	case !protocol.ValidDeviceID(o.Sender.ID):
		return errors.New("sender.id must be 64 lowercase hex characters")
	case o.TotalSize < 0:
		return errors.New("negative total_size")
	}
	switch o.Kind {
	case protocol.KindFiles:
		if o.Text != "" {
			return errors.New("text is only allowed in text offers")
		}
		total, err := validateManifest(o.Files)
		if err != nil {
			return err
		}
		if total != o.TotalSize {
			return errors.New("total_size does not match the sum of the file sizes")
		}
	case protocol.KindText:
		switch {
		case len(o.Files) != 0:
			return errors.New("files are not allowed in text offers")
		case strings.TrimSpace(o.Text) == "":
			return errors.New("empty text")
		case len(o.Text) > protocol.MaxTextBytes:
			return errors.New("text is longer than 1 MiB")
		case o.TotalSize != 0 && o.TotalSize != int64(len(o.Text)):
			return errors.New("total_size does not match the text")
		}
	default:
		return errors.New("kind must be files or text")
	}
	return nil
}

// validateManifest checks manifest entries and returns their total size.
func validateManifest(files []protocol.FileEntry) (int64, error) {
	switch {
	case len(files) == 0:
		return 0, errors.New("no files")
	case len(files) > protocol.MaxFiles:
		return 0, fmt.Errorf("more than %d files", protocol.MaxFiles)
	}
	var total int64
	for i, f := range files {
		if err := fsutil.ValidateRelPath(f.Path); err != nil {
			return 0, fmt.Errorf("file %d: %w", i, err)
		}
		switch {
		case f.Size < 0:
			return 0, fmt.Errorf("file %d: negative size", i)
		case f.Dir && f.Size != 0:
			return 0, fmt.Errorf("file %d: a folder cannot have a size", i)
		case f.Size > math.MaxInt64-total:
			return 0, errors.New("total size is too large")
		}
		total += f.Size
	}
	return total, nil
}

// summarize is fsutil.Summarize with display-safe names: each top-level name is
// shown as it will be saved (fsutil.SanitizeComponent), so control characters and
// bidi overrides from the network never reach notifications or the UI.
func summarize(files []protocol.FileEntry) []protocol.ItemSummary {
	items := fsutil.Summarize(files)
	for i := range items {
		items[i].Name = fsutil.SanitizeComponent(items[i].Name)
	}
	return items
}

// manifestCost measures what an undecided offer's manifest holds in memory, for the
// budget of pending offers from untrusted devices: Σ(len(path) + manifestEntryCost)
// over its entries.
func manifestCost(files []protocol.FileEntry) int64 {
	var n int64
	for _, f := range files {
		n += int64(len(f.Path)) + manifestEntryCost
	}
	return n
}

func countFiles(files []protocol.FileEntry) int {
	n := 0
	for _, f := range files {
		if !f.Dir {
			n++
		}
	}
	return n
}

// enterHandler registers a peer-server call that can end a transfer (and so rewrite
// history), so that Close waits for it (within closeWait) before it saves history for
// the last time. It reports false once the manager is closing; the caller must call
// m.wg.Done when it returns true. Adding under m.mu, which Close holds while it sets
// m.closed, keeps every Add before Close's Wait.
func (m *Manager) enterHandler() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return false
	}
	m.wg.Add(1)
	return true
}
