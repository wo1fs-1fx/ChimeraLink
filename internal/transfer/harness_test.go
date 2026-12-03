package transfer

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"chimeralink/internal/identity"
	"chimeralink/internal/peer"
	"chimeralink/internal/protocol"
)

// fakePolicy is a concurrency-safe in-memory Policy.
type fakePolicy struct {
	mu       sync.Mutex
	dir      string
	mode     protocol.ReceiveMode
	auto     bool
	trusted  map[string]bool
	trustLog []protocol.DeviceInfo
}

func (p *fakePolicy) DownloadDir() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.dir
}

func (p *fakePolicy) ReceiveMode() protocol.ReceiveMode {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.mode
}

func (p *fakePolicy) AutoAcceptTrusted() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.auto
}

func (p *fakePolicy) IsTrusted(id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.trusted[id]
}

func (p *fakePolicy) Trust(dev protocol.DeviceInfo) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.trusted[dev.ID] = true
	p.trustLog = append(p.trustLog, dev)
	return nil
}

func (p *fakePolicy) set(f func(p *fakePolicy)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	f(p)
}

// testNet connects nodes: every node's Lookup resolves the other nodes.
type testNet struct {
	t     *testing.T
	mu    sync.Mutex
	nodes map[string]*node
}

func newNet(t *testing.T) *testNet { return &testNet{t: t, nodes: make(map[string]*node)} }

// node is one ChimeraLink instance: identity, manager and peer server on loopback.
type node struct {
	name   string
	tn     *testNet
	id     *identity.Identity
	m      *Manager
	srv    *peer.Server
	client *peer.Client
	pol    *fakePolicy
	root   string // private temp dir
	dl     string // download folder
	port   int

	addrMu sync.Mutex
	addrs  []string // what others' Lookup returns for this node

	evMu    sync.Mutex
	events  []Event
	evDelay time.Duration // record takes this long per event (a slow consumer; see slowEvents)

	logMu   sync.Mutex
	logDone bool     // the test ended: stop passing lines to t.Logf
	logs    []string // every line the manager and the peer server logged
}

// logCount returns how many log lines of n contain substr.
func (n *node) logCount(substr string) int {
	n.logMu.Lock()
	defer n.logMu.Unlock()
	c := 0
	for _, l := range n.logs {
		if strings.Contains(l, substr) {
			c++
		}
	}
	return c
}

func (tn *testNet) add(name string) *node {
	tn.t.Helper()
	return tn.addWith(name, nil)
}

// addWith is add with a given identity (nil: a new one).
func (tn *testNet) addWith(name string, id *identity.Identity) *node {
	t := tn.t
	t.Helper()
	root := t.TempDir()
	var err error
	if id == nil {
		if id, err = identity.LoadOrCreate(filepath.Join(root, "config")); err != nil {
			t.Fatal(err)
		}
	}
	n := &node{
		name: name, tn: tn, id: id, root: root,
		dl:  filepath.Join(root, "Downloads"),
		pol: &fakePolicy{mode: protocol.ReceiveEveryone, auto: true, trusted: map[string]bool{}},
	}
	n.pol.dir = n.dl
	n.client = peer.NewClient(id)

	logf := func(format string, args ...any) {
		n.logMu.Lock()
		defer n.logMu.Unlock()
		n.logs = append(n.logs, fmt.Sprintf(format, args...))
		if !n.logDone {
			t.Logf(name+": "+format, args...)
		}
	}
	n.m = NewManager(Options{
		Identity:        id,
		Client:          n.client,
		Policy:          n.pol,
		Self:            n.info,
		Lookup:          tn.lookup,
		OnEvent:         n.record,
		HistoryFile:     filepath.Join(root, "config", "history.json"),
		DecisionTimeout: 20 * time.Second,
		Logf:            logf,
	})
	n.srv = peer.NewServer(id, n.m, logf)
	if n.port, err = n.srv.Start(0); err != nil {
		t.Fatal(err)
	}
	n.addrs = []string{"127.0.0.1:" + strconv.Itoa(n.port)}
	tn.mu.Lock()
	tn.nodes[id.ID] = n
	tn.mu.Unlock()
	t.Cleanup(func() {
		n.srv.Close()
		n.m.Close()
		n.client.CloseIdle()
		n.logMu.Lock()
		n.logDone = true
		n.logMu.Unlock()
	})
	return n
}

func (n *node) info() protocol.DeviceInfo {
	return protocol.DeviceInfo{
		ID: n.id.ID, Name: n.name, Platform: protocol.PlatformMac, Kind: "laptop",
		Version: "test", Protocol: protocol.Version, Port: n.port, Receive: n.pol.ReceiveMode(),
	}
}

func (tn *testNet) lookup(id string) (protocol.DeviceInfo, []string, bool) {
	tn.mu.Lock()
	n := tn.nodes[id]
	tn.mu.Unlock()
	if n == nil {
		return protocol.DeviceInfo{}, nil, false
	}
	n.addrMu.Lock()
	defer n.addrMu.Unlock()
	return n.info(), slices.Clone(n.addrs), true
}

func (n *node) setAddrs(addrs ...string) {
	n.addrMu.Lock()
	defer n.addrMu.Unlock()
	n.addrs = addrs
}

func (n *node) record(ev Event) {
	n.evMu.Lock()
	delay := n.evDelay
	n.evMu.Unlock()
	if delay > 0 {
		time.Sleep(delay)
	}
	n.evMu.Lock()
	defer n.evMu.Unlock()
	n.events = append(n.events, ev)
}

// slowEvents makes n take d to take each event, like an event consumer on a loaded
// host: events then reach n.events well after Get shows the state they report.
func (n *node) slowEvents(d time.Duration) {
	n.evMu.Lock()
	defer n.evMu.Unlock()
	n.evDelay = d
}

// drainEvents waits (at most 10 s) until every event that n's manager queued so far
// was delivered to n.record. Events reach Options.OnEvent from the manager's
// dispatcher goroutine, after Get already shows the change, so a check that nothing
// was published drains the dispatcher first: otherwise it misses an event that is
// still on its way.
func (n *node) drainEvents(t testing.TB) {
	t.Helper()
	n.m.mu.Lock()
	running, idle := n.m.evRunning, n.m.evIdle
	n.m.mu.Unlock()
	if !running {
		return // nothing queued: the dispatcher runs whenever an event waits
	}
	select {
	case <-idle:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s: events still undelivered after 10s", n.name)
	}
}

// waitEvent waits (at most 10 s) until an event for transfer id that matches was
// delivered to n, and returns the events delivered for it by then, in order. Get can
// show a state before its event arrives (see drainEvents).
func (n *node) waitEvent(t testing.TB, id, what string, match func(Event) bool) []Event {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		evs := n.eventsFor(id)
		if slices.ContainsFunc(evs, match) {
			return evs
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: no event %s for %.8s within 10s; events: %+v", n.name, what, id, evs)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// eventsFor returns the events delivered so far for one transfer.
func (n *node) eventsFor(id string) []Event {
	n.evMu.Lock()
	defer n.evMu.Unlock()
	var out []Event
	for _, ev := range n.events {
		if ev.Transfer.ID == id {
			out = append(out, ev)
		}
	}
	return out
}

func (n *node) trust(other *node) {
	n.pol.set(func(p *fakePolicy) { p.trusted[other.id.ID] = true })
}

// waitFor polls cond until it is true or the timeout expires.
func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %v waiting for %s", timeout, what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// waitState waits until transfer id on n is in one of the given states.
func (n *node) waitState(t *testing.T, id string, want ...State) Snapshot {
	t.Helper()
	var s Snapshot
	waitFor(t, 20*time.Second, fmt.Sprintf("%s: transfer %.8s in %v", n.name, id, want), func() bool {
		var ok bool
		s, ok = n.m.Get(id)
		return ok && slices.Contains(want, s.State)
	})
	return s
}

// waitTerminal waits until transfer id on n is terminal.
func (n *node) waitTerminal(t *testing.T, id string) Snapshot {
	t.Helper()
	return n.waitState(t, id, StateDone, StateDeclined, StateFailed, StateCancelled)
}

// waitEventState waits until an event with the given state was delivered.
func (n *node) waitEventState(t *testing.T, id string, st State) {
	t.Helper()
	waitFor(t, 10*time.Second, fmt.Sprintf("%s: event %s for %.8s", n.name, st, id), func() bool {
		return slices.ContainsFunc(n.eventsFor(id), func(ev Event) bool { return ev.Transfer.State == st })
	})
}

// noPartialDir waits until the receiver's temporary folder is gone.
func (n *node) noPartialDir(t *testing.T) {
	t.Helper()
	waitFor(t, 10*time.Second, n.name+": .chimeralink-partial removed", func() bool {
		_, err := os.Lstat(filepath.Join(n.dl, partialDirName))
		return os.IsNotExist(err)
	})
}

func randBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

// writeTestFile creates a file (and its parents) with the given content and mtime.
func writeTestFile(t *testing.T, path string, data []byte, mode os.FileMode, mtime time.Time) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	if !mtime.IsZero() {
		if err := os.Chtimes(path, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

// assertSameTree checks that dst mirrors src: same entries, bytes, mtimes (ms) and,
// on unix, file modes.
func assertSameTree(t *testing.T, src, dst string) {
	t.Helper()
	type info struct {
		dir   bool
		size  int64
		mtime int64
		mode  fs.FileMode
		data  []byte
	}
	scan := func(root string) map[string]info {
		out := map[string]info{}
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, p)
			fi, err := d.Info()
			if err != nil {
				return err
			}
			in := info{dir: d.IsDir(), mtime: fi.ModTime().UnixMilli(), mode: fi.Mode().Perm()}
			if !d.IsDir() {
				in.size = fi.Size()
				if in.data, err = os.ReadFile(p); err != nil {
					return err
				}
			}
			out[filepath.ToSlash(rel)] = in
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	a, b := scan(src), scan(dst)
	if len(a) != len(b) {
		t.Errorf("tree %s has %d entries, %s has %d", src, len(a), dst, len(b))
	}
	for rel, ia := range a {
		ib, ok := b[rel]
		switch {
		case !ok:
			t.Errorf("%s missing in %s", rel, dst)
		case ia.dir != ib.dir || ia.size != ib.size || !bytes.Equal(ia.data, ib.data):
			t.Errorf("%s differs (dir %v/%v, size %d/%d)", rel, ia.dir, ib.dir, ia.size, ib.size)
		case ia.mtime != ib.mtime:
			t.Errorf("%s mtime %v, want %v", rel, time.UnixMilli(ib.mtime), time.UnixMilli(ia.mtime))
		case runtime.GOOS != "windows" && !ia.dir && ia.mode != ib.mode:
			t.Errorf("%s mode %v, want %v", rel, ib.mode, ia.mode)
		}
	}
}

// listDir returns the names in dir (without the partial folder).
func listDir(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		if e.Name() != partialDirName {
			names = append(names, e.Name())
		}
	}
	return names
}

// rawPost sends a JSON body to another node's peer API as node from, with from's
// client certificate, and returns the status code and body.
func rawPost(t *testing.T, from, to *node, path string, body any) (int, []byte) {
	t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	c := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: true, MinVersion: tls.VersionTLS13,
			Certificates: []tls.Certificate{from.id.Certificate},
		},
		DisableKeepAlives: true,
	}}
	resp, err := c.Post("https://127.0.0.1:"+strconv.Itoa(to.port)+path, "application/json", bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, out
}

// revealDirect plays the sender's part of the verification for an offer handed
// straight to m (HandleOffer, no TLS): it asks for the receiver's commitment until m
// gives one (or stop is closed), reveals a new nonce and checks the receiver's nonce
// that comes back against the commitment. It returns the code the sender would show
// ("" when it stopped first or the verification failed).
func revealDirect(m *Manager, senderID, transferID string, stop <-chan struct{}) string {
	for {
		if st, ok := m.HandleStatus(senderID, transferID); ok && st.SASCommit != "" {
			ours := protocol.NewSASNonce()
			theirs, code, _ := m.HandleSAS(senderID, transferID, ours)
			if code != http.StatusOK || protocol.SASCommitment(theirs) != st.SASCommit {
				return ""
			}
			return protocol.SASCode(senderID, m.selfID, ours, theirs)
		}
		select {
		case <-stop:
			return ""
		case <-time.After(2 * time.Millisecond):
		}
	}
}

// revealOver is revealDirect over the network, with the sender's peer client c.
func revealOver(c *peer.Client, addr, receiverID, senderID, transferID string, stop <-chan struct{}) string {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-stop:
			cancel()
		case <-ctx.Done():
		}
	}()
	for {
		if st, err := c.Status(ctx, addr, receiverID, transferID); err == nil && st.SASCommit != "" {
			ours := protocol.NewSASNonce()
			theirs, err := c.RevealSAS(ctx, addr, receiverID, transferID, ours)
			if err != nil || protocol.SASCommitment(theirs) != st.SASCommit {
				return ""
			}
			return protocol.SASCode(senderID, receiverID, ours, theirs)
		}
		select {
		case <-ctx.Done():
			return ""
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// waitCode waits until transfer id on n carries its verification code.
func (n *node) waitCode(t *testing.T, id string) Snapshot {
	t.Helper()
	var s Snapshot
	waitFor(t, 20*time.Second, fmt.Sprintf("%s: verification code of %.8s", n.name, id), func() bool {
		var ok bool
		s, ok = n.m.Get(id)
		return ok && s.VerifyCode != ""
	})
	return s
}

// noGoErrors fails if a user-facing reason leaks Go error text.
func noGoErrors(t *testing.T, reason string) {
	t.Helper()
	for _, bad := range []string{"dial tcp", "peer:", "fsutil:", "read tcp", "write tcp", "EOF", "context canceled", "tls:", "http:"} {
		if strings.Contains(reason, bad) {
			t.Errorf("reason %q leaks %q", reason, bad)
		}
	}
}
