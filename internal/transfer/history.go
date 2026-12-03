package transfer

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"chimeralink/internal/protocol"
)

const (
	maxHistoryText  = 4 << 10  // longest text stored in the history file
	maxHistoryBytes = 64 << 20 // read at most this much of the history file
)

// loadHistory restores finished transfers from Options.HistoryFile. Entries that
// were not terminal are restored as failed ("Interrupted"). It keeps what keptLocked
// keeps, and the revision counter continues above the largest stored revision.
//
// Entries are decoded one at a time and their item lists capped at once (files
// written by older versions may hold huge ones). A damaged or oversized file keeps
// the entries before the damage (the file lists the newest first) instead of
// losing all of them.
func (m *Manager) loadHistory() {
	path := m.opts.HistoryFile
	if path == "" {
		return
	}
	snaps, err := readHistory(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return
	case err != nil:
		m.logf("transfer: history file %s is damaged or too large (%v); keeping %d entries", path, err, len(snaps))
	}
	slices.SortFunc(snaps, func(a, b Snapshot) int { return b.CreatedAt.Compare(a.CreatedAt) })
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range snaps {
		m.rev = max(m.rev, s.Rev)
	}
	for _, s := range snaps {
		x := xferFromHistory(s)
		if x == nil || m.transfers[x.id] != nil {
			continue
		}
		if x.state != s.State {
			m.rev++ // restored as failed: a change of its own
			x.rev = m.rev
		}
		m.transfers[x.id] = x
	}
	_, drop := m.keptLocked()
	for _, x := range drop {
		delete(m.transfers, x.id)
	}
}

// readHistory decodes the history file (a JSON list of snapshots, at most
// maxHistoryBytes) entry by entry, capping each entry's items as it goes. Entries
// that do not fit the Snapshot type are skipped. On a damaged or oversized file it
// returns the entries read so far together with the error.
func readHistory(path string) ([]Snapshot, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	dec := json.NewDecoder(io.LimitReader(f, maxHistoryBytes))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('[') {
		if err == nil {
			err = errors.New("not a list of transfers")
		}
		return nil, err
	}
	var snaps []Snapshot
	for dec.More() {
		var s Snapshot
		if err := dec.Decode(&s); err != nil {
			if _, ok := errors.AsType[*json.UnmarshalTypeError](err); ok {
				continue // the decoder consumed the whole entry
			}
			return snaps, err
		}
		s.ItemCount = max(s.ItemCount, len(s.Items)) // 0 in files written before item_count
		s.Items = capItems(s.Items)
		snaps = append(snaps, s)
	}
	return snaps, nil
}

// xferFromHistory rebuilds a terminal transfer record from a stored snapshot (nil
// if the entry is unusable).
func xferFromHistory(s Snapshot) *xfer {
	if !protocol.ValidID(s.ID) || (s.Direction != Incoming && s.Direction != Outgoing) ||
		(s.Kind != protocol.KindFiles && s.Kind != protocol.KindText) || !s.State.valid() {
		return nil
	}
	// A verification code only matters while the transfer is decided on: history has
	// none (files written by older versions hold a code of the device pair; it is
	// dropped).
	x := &xfer{
		id:           s.ID,
		dir:          s.Direction,
		kind:         s.Kind,
		peer:         s.Peer,
		createdAt:    s.CreatedAt,
		browser:      s.BrowserUpload,
		text:         s.Text,
		doneCh:       make(chan struct{}),
		items:        capItems(s.Items),
		itemCount:    max(s.ItemCount, len(s.Items)),
		fileCount:    s.FileCount,
		totalBytes:   s.TotalBytes,
		state:        s.State,
		reason:       s.Reason,
		rev:          s.Rev,
		autoAccepted: s.AutoAccepted,
		trusted:      s.Trusted,
		savedPaths:   s.SavedPaths,
		updatedAt:    s.UpdatedAt,
		finishedAt:   s.FinishedAt,
	}
	x.doneBytes.Store(s.DoneBytes)
	if !x.state.Terminal() {
		x.state, x.reason = StateFailed, reasonShutdown
	}
	if x.finishedAt == nil {
		t := x.updatedAt
		if t.IsZero() {
			t = time.Now()
		}
		x.finishedAt = &t
	}
	switch x.state {
	case StateDeclined, StateFailed, StateCancelled:
		x.respStatus = protocol.Status(x.state)
	case StateDone:
		x.respStatus = protocol.StatusDone
	}
	// The file does not say whether an incoming offer was ever accepted: one that
	// ended declined or cancelled with nothing received counts as unaccepted (for
	// maxKeptUnaccepted, together with the sender not being trusted).
	x.unaccepted = x.dir == Incoming && (x.state == StateDeclined || x.state == StateCancelled) &&
		s.DoneBytes == 0 && len(s.SavedPaths) == 0
	close(x.doneCh)
	return x
}

// saveHistory atomically rewrites the history file with the finished transfers that
// keptLocked keeps. Must be called without m.mu held.
func (m *Manager) saveHistory() {
	path := m.opts.HistoryFile
	if path == "" {
		return
	}
	m.histMu.Lock()
	defer m.histMu.Unlock()
	m.mu.Lock()
	kept, _ := m.keptLocked()
	snaps := make([]Snapshot, len(kept))
	for i, x := range kept {
		snaps[i] = x.snapshotLocked()
		snaps[i].BytesPerSec = 0
		snaps[i].VerifyCode = "" // see xferFromHistory
		if len(snaps[i].Text) > maxHistoryText {
			snaps[i].Text = truncateText(snaps[i].Text, maxHistoryText)
		}
	}
	m.mu.Unlock()
	data, err := json.Marshal(snaps)
	if err == nil {
		err = writeFileAtomic(path, data, 0o600)
	}
	if err != nil {
		m.logf("transfer: saving history: %v", err)
	}
}

// truncateText cuts s to at most max bytes on a rune boundary, ending in "…".
func truncateText(s string, max int) string {
	const ellipsis = "…"
	n := max - len(ellipsis)
	for n > 0 && n < len(s) && !isRuneStart(s[n]) {
		n--
	}
	return s[:n] + ellipsis
}

func isRuneStart(b byte) bool { return b&0xC0 != 0x80 }

// writeFileAtomic writes data to a temporary file next to path and renames it into
// place, so a crash never leaves a truncated file.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+"-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	ok := false
	defer func() {
		if !ok {
			f.Close()
			os.Remove(tmp)
		}
	}()
	if err := f.Chmod(perm); err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	ok = true
	return nil
}
