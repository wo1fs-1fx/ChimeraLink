package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"chimeralink/internal/app"
	"chimeralink/internal/protocol"
	"chimeralink/internal/transfer"
)

// replayBackend replays a fixed event stream (watchTransfer only uses Events).
type replayBackend struct {
	backend
	events [][2]string // event name, JSON data
}

func (b replayBackend) Events(_ context.Context, fn func(string, []byte) error) error {
	for _, ev := range b.events {
		if err := fn(ev[0], []byte(ev[1])); err != nil {
			return err
		}
	}
	return errors.New("the event stream ended")
}

// TestWatchTransferIgnoresStaleRevisions: the "hello" of the event stream can be
// newer than "transfer" events still queued behind it. Those older snapshots (a
// smaller rev) are ignored, so the output never goes back to an earlier state or
// repeats "Waiting…" (SPEC §8.4). Rev 0 (unknown, older cores) is never stale.
func TestWatchTransferIgnoresStaleRevisions(t *testing.T) {
	const id = "abcdabcdabcdabcdabcdabcdabcdabcd"
	items := []protocol.ItemSummary{{Name: "big.iso", Files: 1, Size: 100}}
	snap := func(state transfer.State, rev uint64) transfer.Snapshot {
		return transfer.Snapshot{ID: id, Direction: transfer.Outgoing, State: state, Peer: transfer.PeerRef{Name: "ubuntu"},
			Items: items, ItemCount: 1, FileCount: 1, TotalBytes: 100, Rev: rev}
	}
	hello := func(s transfer.Snapshot) [2]string {
		data, _ := json.Marshal(app.State{Transfers: []transfer.Snapshot{s}})
		return [2]string{"hello", string(data)}
	}
	event := func(s transfer.Snapshot) [2]string {
		data, _ := json.Marshal(s)
		return [2]string{"transfer", string(data)}
	}
	for _, tc := range []struct {
		name    string
		events  [][2]string
		want    string
		lastRev uint64
	}{
		{
			name: "events queued behind a newer hello",
			events: [][2]string{
				hello(snap(transfer.StateWaiting, 5)),
				event(snap(transfer.StatePreparing, 3)),
				event(snap(transfer.StateWaiting, 4)),
				event(snap(transfer.StateWaiting, 5)),
				event(snap(transfer.StateTransferring, 6)),
				event(snap(transfer.StateWaiting, 4)),
				event(snap(transfer.StateDone, 8)),
			},
			want:    "Waiting for ubuntu to accept big.iso...\nSending big.iso to ubuntu...\n",
			lastRev: 8,
		},
		{
			name: "no revisions (an older core)",
			events: [][2]string{
				hello(snap(transfer.StatePreparing, 0)),
				event(snap(transfer.StateWaiting, 0)),
				event(snap(transfer.StateTransferring, 7)),
				event(snap(transfer.StateDone, 0)),
			},
			want: "Preparing big.iso...\nWaiting for ubuntu to accept big.iso...\nSending big.iso to ubuntu...\n",
		},
	} {
		var buf bytes.Buffer
		p := newProgress(&buf, false)
		last, err := watchTransfer(context.Background(), replayBackend{events: tc.events}, id, p.update)
		p.finish()
		if err != nil || last.State != transfer.StateDone || last.Rev != tc.lastRev {
			t.Errorf("%s: last %s rev %d, err %v", tc.name, last.State, last.Rev, err)
		}
		if buf.String() != tc.want {
			t.Errorf("%s: output\n%s\nwant\n%s", tc.name, buf.String(), tc.want)
		}
	}
}

// TestSendToPrintsEachStateOnce runs "send --to" with stdout not a terminal against
// a core whose event stream delivers older snapshots after its hello.
func TestSendToPrintsEachStateOnce(t *testing.T) {
	dir := t.TempDir()
	fi := startFakeInstance(t, dir)
	id := strings.Repeat("ef", 16)
	snap := func(state transfer.State, rev uint64) transfer.Snapshot {
		return transfer.Snapshot{ID: id, Direction: transfer.Outgoing, State: state, Peer: transfer.PeerRef{ID: idGaming, Name: "Gaming PC"},
			Items: []protocol.ItemSummary{{Name: "hello.txt", Files: 1, Size: 2}}, ItemCount: 1, FileCount: 1, TotalBytes: 2,
			VerifyCode: "123 456", Rev: rev}
	}
	frame := func(s transfer.Snapshot) string {
		data, _ := json.Marshal(s)
		return "event: transfer\ndata: " + string(data) + "\n\n"
	}
	fi.mu.Lock()
	fi.state.Transfers = []transfer.Snapshot{snap(transfer.StateWaiting, 5)} // the hello
	fi.after = []string{frame(snap(transfer.StatePreparing, 3)), frame(snap(transfer.StateWaiting, 4)), frame(snap(transfer.StateDone, 9))}
	fi.mu.Unlock()
	file := writeTemp(t, "hello.txt", "hi")
	code, out, errOut := runCLI(t, "--config-dir", dir, "send", "--to", "4F2A-9C1B", file)
	want := "Waiting for Gaming PC to accept hello.txt... (verification code 123 456)\nSent hello.txt to Gaming PC.\n"
	if code != exitOK || out != want {
		t.Fatalf("send = %d %q, output\n%s\nwant\n%s", code, errOut, out, want)
	}
}

// TestProgressShowsCodeOnceKnown: the verification code arrives while the transfer is
// waiting (once the receiver asks its user), after the waiting line was printed: the
// line with the code follows, on a terminal at once.
func TestProgressShowsCodeOnceKnown(t *testing.T) {
	s := transfer.Snapshot{State: transfer.StateWaiting, Peer: transfer.PeerRef{Name: "ubuntu"},
		Items: []protocol.ItemSummary{{Name: "big.iso", Files: 1}}, ItemCount: 1, FileCount: 1}
	withCode := s
	withCode.VerifyCode = "482 913"
	sending := withCode
	sending.State = transfer.StateTransferring
	for _, tty := range []bool{false, true} {
		var buf bytes.Buffer
		p := newProgress(&buf, tty)
		for _, snap := range []transfer.Snapshot{s, withCode, withCode, sending} {
			p.update(snap)
		}
		p.finish()
		out := buf.String()
		const waiting = "Waiting for ubuntu to accept big.iso..."
		if !tty && out != waiting+"\n"+waiting+" (verification code 482 913)\nSending big.iso to ubuntu...\n" {
			t.Errorf("not a terminal: output\n%s", out)
		}
		if tty && (!strings.Contains(out, "\r"+waiting+" (verification code 482 913)") || strings.Count(out, "(verification code") != 1) {
			t.Errorf("terminal: output %q", out)
		}
	}
}

// TestItemCountInOutput: transfers are described with their total number of
// top-level items (item_count), not with the number of items listed in the snapshot,
// which stops at the first 50. Snapshots of older versions have no item_count.
func TestItemCountInOutput(t *testing.T) {
	listed := make([]protocol.ItemSummary, 50)
	for i := range listed {
		listed[i] = protocol.ItemSummary{Name: fmt.Sprintf("IMG_%04d.jpg", i), Files: 1, Size: 1}
	}
	for _, tc := range []struct {
		s    transfer.Snapshot
		want string
	}{
		{transfer.Snapshot{Items: listed, ItemCount: 75, FileCount: 75}, "75 items"},
		{transfer.Snapshot{Items: listed[:3], FileCount: 3}, "3 items"}, // older history
		{transfer.Snapshot{Items: listed[:1], ItemCount: 1, FileCount: 1}, "IMG_0000.jpg"},
		{transfer.Snapshot{Items: []protocol.ItemSummary{{Name: "Photos", Dir: true, Files: 12}}, ItemCount: 1, FileCount: 12}, "Photos (12 files)"},
		{transfer.Snapshot{Items: []protocol.ItemSummary{}, ItemCount: 2, FileCount: 7}, "2 items"},
		{transfer.Snapshot{Items: []protocol.ItemSummary{}, ItemCount: 1}, "1 item"},
		{transfer.Snapshot{Kind: protocol.KindText, Items: []protocol.ItemSummary{}}, "a text snippet"},
	} {
		if got := transferSummary(tc.s); got != tc.want {
			t.Errorf("transferSummary(%d listed, item_count %d) = %q, want %q", len(tc.s.Items), tc.s.ItemCount, got, tc.want)
		}
	}
	s := transfer.Snapshot{State: transfer.StateWaiting, Peer: transfer.PeerRef{Name: "ubuntu"}, Items: listed, ItemCount: 75, FileCount: 75}
	for state, want := range map[transfer.State]string{
		transfer.StatePreparing:    "Preparing 75 items...",
		transfer.StateWaiting:      "Waiting for ubuntu to accept 75 items...",
		transfer.StateTransferring: "Sending 75 items to ubuntu...",
	} {
		s.State = state
		if got := progressLine(s, false); got != want {
			t.Errorf("%s: %q, want %q", state, got, want)
		}
	}
	s.State = transfer.StateDone
	if got := outcome(s); got != "Sent 75 items to ubuntu." {
		t.Errorf("outcome = %q", got)
	}
	if got := progressLine(transfer.Snapshot{State: transfer.StatePreparing, Items: []protocol.ItemSummary{}}, false); got != "Preparing..." {
		t.Errorf("nothing counted yet = %q", got)
	}

	// "chimeralink accept" names the total as well.
	dir := t.TempDir()
	fi := startFakeInstance(t, dir)
	pendingID := "abcd" + strings.Repeat("0", 28)
	fi.mu.Lock()
	fi.state.Transfers = []transfer.Snapshot{{ID: pendingID, Direction: transfer.Incoming, State: transfer.StatePending,
		Peer: transfer.PeerRef{Name: "NAS"}, Items: listed, ItemCount: 120, FileCount: 400}}
	fi.mu.Unlock()
	if code, out, errOut := runCLI(t, "--config-dir", dir, "accept", "abcd"); code != exitOK || out != "Accepted 120 items from NAS.\n" {
		t.Fatalf("accept = %d %q %q", code, out, errOut)
	}
}
