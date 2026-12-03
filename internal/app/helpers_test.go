package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"chimeralink/internal/discovery"
	"chimeralink/internal/platform"
	"chimeralink/internal/protocol"
	"chimeralink/internal/transfer"
)

const (
	testSelfID = "1111111111111111111111111111111111111111111111111111111111111111"
	testPeerID = "2222222222222222222222222222222222222222222222222222222222222222"
	testXferID = "0123456789abcdef0123456789abcdef"
)

// ---- fake OS integration ----

type startCall struct {
	exe  string
	args []string
}

type fakeSys struct {
	mu            sync.Mutex
	notes         []platform.Notification
	windows       []string
	urls          []string
	revealed      []string
	opened        []string
	clipboard     string
	readClipErr   error
	keepAwake     []bool
	loginItem     bool
	loginCalls    []bool
	setLoginErr   error
	pickPaths     []string
	pickErr       error
	pickDir       string
	installed     bool
	location      string
	selfInstall   platform.InstallResult
	selfInstErr   error
	installOpts   []platform.InstallOptions // SelfInstallWith calls
	defaultOpts   platform.InstallOptions
	session       bool // HasDesktopSession
	integrations  int
	integErr      error
	started       []startCall
	startErr      error
	warnings      []string
	firewallCalls int
	windowErr     error                                    // openAppWindow fails, quoting the URL like xdg-open does
	goos          string                                   // App.goos for the login-item rules ("" = runtime.GOOS)
	peerUID       int                                      // what loopbackPeerUID reports
	peerUIDKnown  bool                                     // (false = unknown, the default)
	peerLookup    func(local, remote net.Addr) (int, bool) // replaces peerUID/peerUIDKnown
	peerLookups   [2][]string                              // local and remote address of every lookup
	peerUIDWorks  bool                                     // what loopbackPeerUIDWorks reports
	configDir     string                                   // the default config directory ("" = unknown)
	socketStops   int                                      // stopUISocket calls
	socketStopErr error                                    // what stopUISocket returns
	socketStopped chan struct{}                            // stopUISocket waits for it (nil: doesn't wait)

	// Login items are tied to an executable, as on the real OSes: launchAtLogin only
	// reports an item that starts exe (the running executable).
	exe            string // the running executable ("" in most tests)
	loginTarget    string // the executable the login item starts
	removeOnOptOut bool   // SelfInstallWith{Autostart: false} removes an item instead of re-pointing it
}

// setPeerUID changes what loopbackPeerUID reports (for new connections).
func (f *fakeSys) setPeerUID(uid int, known bool) {
	f.mu.Lock()
	f.peerUID, f.peerUIDKnown = uid, known
	f.mu.Unlock()
}

func newFakeSys() *fakeSys {
	return &fakeSys{installed: true, session: true, defaultOpts: platform.InstallOptions{Service: true, Autostart: true}}
}

// setSession changes what HasDesktopSession reports.
func (f *fakeSys) setSession(on bool) { f.mu.Lock(); f.session = on; f.mu.Unlock() }

func (f *fakeSys) funcs() *osFuncs {
	lock := func(fn func()) { f.mu.Lock(); defer f.mu.Unlock(); fn() }
	return &osFuncs{
		notify: func(n platform.Notification) error { lock(func() { f.notes = append(f.notes, n) }); return nil },
		openAppWindow: func(u string) (err error) {
			lock(func() {
				f.windows = append(f.windows, u)
				if f.windowErr != nil {
					err = fmt.Errorf("xdg-open: %w for opening '%s'", f.windowErr, u)
				}
			})
			return
		},
		openURL:  func(u string) error { lock(func() { f.urls = append(f.urls, u) }); return nil },
		reveal:   func(p string) error { lock(func() { f.revealed = append(f.revealed, p) }); return nil },
		openPath: func(p string) error { lock(func() { f.opened = append(f.opened, p) }); return nil },
		copyToClipboard: func(s string) error {
			lock(func() { f.clipboard = s })
			return nil
		},
		readClipboard: func() (s string, err error) {
			lock(func() { s, err = f.clipboard, f.readClipErr })
			return
		},
		pickFiles:     func() (p []string, err error) { lock(func() { p, err = f.pickPaths, f.pickErr }); return },
		pickFolders:   func() (p []string, err error) { lock(func() { p, err = f.pickPaths, f.pickErr }); return },
		pickDirectory: func(string) (d string, err error) { lock(func() { d, err = f.pickDir, f.pickErr }); return },
		keepAwake:     func(on bool) { lock(func() { f.keepAwake = append(f.keepAwake, on) }) },
		setLaunchAtLogin: func(on bool) (err error) {
			lock(func() {
				f.loginCalls = append(f.loginCalls, on)
				if err = f.setLoginErr; err == nil {
					f.loginItem, f.loginTarget = on, ""
					if on {
						f.loginTarget = f.exe
					}
				}
			})
			return
		},
		launchAtLogin: func() (b bool) { lock(func() { b = f.loginItem && f.loginTarget == f.exe }); return },
		installIntegrations: func() (platform.InstallResult, error) {
			var err error
			lock(func() { f.integrations++; err = f.integErr })
			return platform.InstallResult{Installed: []string{"menu"}, Notes: []string{"integrated"}}, err
		},
		removeIntegrations: func() error { return nil },
		selfInstallWith: func(o platform.InstallOptions) (r platform.InstallResult, err error) {
			lock(func() {
				f.installOpts = append(f.installOpts, o)
				if r, err = f.selfInstall, f.selfInstErr; err != nil {
					return
				}
				switch {
				case o.Autostart:
					f.loginItem, f.loginTarget = true, f.location
				case f.loginItem && f.removeOnOptOut:
					f.loginItem, f.loginTarget = false, ""
				case f.loginItem:
					f.loginTarget = f.location // kept and pointed at the installed copy
				}
			})
			return
		},
		installOptions:   func() (o platform.InstallOptions) { lock(func() { o = f.defaultOpts }); return },
		desktopReachable: func() (b bool) { lock(func() { b = f.session }); return },
		repairFirewall:   func() error { lock(func() { f.firewallCalls++ }); return platform.ErrUnsupported },
		networkWarnings: func() (w []string) {
			lock(func() { w = slices.Clone(f.warnings) })
			return
		},
		startDetached: func(exe string, args []string) (err error) {
			lock(func() { f.started = append(f.started, startCall{exe, slices.Clone(args)}); err = f.startErr })
			return
		},
		isInstalled:        func() (b bool) { lock(func() { b = f.installed }); return },
		installLocation:    func() (s string) { lock(func() { s = f.location }); return },
		executablePath:     func() (string, error) { return "", errors.New("no executable in tests") },
		appBundlePath:      func() string { return "" },
		traySetBusy:        func(bool) {},
		traySetReceiveMode: func(protocol.ReceiveMode) {},
		trayQuit:           func() {},
		loopbackPeerUID: func(local, remote net.Addr) (uid int, ok bool) {
			var lookup func(local, remote net.Addr) (int, bool)
			lock(func() {
				f.peerLookups[0] = append(f.peerLookups[0], local.String())
				f.peerLookups[1] = append(f.peerLookups[1], remote.String())
				uid, ok, lookup = f.peerUID, f.peerUIDKnown, f.peerLookup
			})
			if lookup != nil {
				return lookup(local, remote)
			}
			return
		},
		loopbackPeerUIDWorks: func() (b bool) { lock(func() { b = f.peerUIDWorks }); return },
		configDir: func() (d string, err error) {
			lock(func() { d = f.configDir })
			if d == "" {
				err = errors.New("no default config directory in tests")
			}
			return
		},
		stopUISocket: func() (err error) {
			var wait chan struct{}
			lock(func() { f.socketStops++; err, wait = f.socketStopErr, f.socketStopped })
			if wait != nil {
				<-wait
			}
			return
		},
	}
}

// sysState is a copy of what the fake OS integration recorded.
type sysState struct {
	notes        []platform.Notification
	windows      []string
	urls         []string
	revealed     []string
	opened       []string
	clipboard    string
	keepAwake    []bool
	loginCalls   []bool
	loginItem    bool
	loginTarget  string
	integrations int
	started      []startCall
	installOpts  []platform.InstallOptions
}

func (f *fakeSys) snapshot() sysState {
	f.mu.Lock()
	defer f.mu.Unlock()
	return sysState{
		notes: slices.Clone(f.notes), windows: slices.Clone(f.windows), urls: slices.Clone(f.urls),
		revealed: slices.Clone(f.revealed), opened: slices.Clone(f.opened), clipboard: f.clipboard,
		keepAwake: slices.Clone(f.keepAwake), loginCalls: slices.Clone(f.loginCalls), loginItem: f.loginItem,
		loginTarget: f.loginTarget, integrations: f.integrations, started: slices.Clone(f.started),
		installOpts: slices.Clone(f.installOpts),
	}
}

// ---- fake transfer manager ----

type fakeManager struct {
	mu           sync.Mutex
	snaps        map[string]transfer.Snapshot
	sentPaths    [][]string
	sentTexts    []string
	browserSends []int // manifest entries of every SendBrowser call
	sendErr      error
	actionErr    error
	accepted     map[string]bool
	declined     []string
	cancelled    []string
	cleared      int
	pending      int
	active       int
	supplied     []int
	closed       bool
}

func newFakeManager() *fakeManager {
	return &fakeManager{snaps: map[string]transfer.Snapshot{}, accepted: map[string]bool{}}
}

func (m *fakeManager) SendPaths(peerID string, paths []string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sendErr != nil {
		return "", m.sendErr
	}
	m.sentPaths = append(m.sentPaths, slices.Clone(paths))
	return testXferID, nil
}

func (m *fakeManager) SendText(peerID, text string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sendErr != nil {
		return "", m.sendErr
	}
	m.sentTexts = append(m.sentTexts, text)
	return testXferID, nil
}

func (m *fakeManager) SendBrowser(peerID string, files []protocol.FileEntry) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.browserSends = append(m.browserSends, len(files))
	return testXferID, m.sendErr
}

func (m *fakeManager) SupplyBrowserFile(ctx context.Context, id string, index int, body io.Reader) error {
	if _, err := io.Copy(io.Discard, body); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.supplied = append(m.supplied, index)
	return m.actionErr
}

func (m *fakeManager) Accept(id string, trust bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.actionErr != nil {
		return m.actionErr
	}
	m.accepted[id] = trust
	return nil
}

func (m *fakeManager) Decline(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.declined = append(m.declined, id)
	return m.actionErr
}

func (m *fakeManager) Cancel(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cancelled = append(m.cancelled, id)
	return m.actionErr
}

func (m *fakeManager) Get(id string) (transfer.Snapshot, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.snaps[id]
	return s, ok
}

func (m *fakeManager) List() []transfer.Snapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []transfer.Snapshot
	for _, s := range m.snaps {
		out = append(out, s)
	}
	return out
}

func (m *fakeManager) ClearFinished() { m.mu.Lock(); m.cleared++; m.mu.Unlock() }

func (m *fakeManager) ActiveCount() int { m.mu.Lock(); defer m.mu.Unlock(); return m.active }

func (m *fakeManager) PendingCount() int { m.mu.Lock(); defer m.mu.Unlock(); return m.pending }

func (m *fakeManager) Close() { m.mu.Lock(); m.closed = true; m.mu.Unlock() }

func (m *fakeManager) put(s transfer.Snapshot) { m.mu.Lock(); m.snaps[s.ID] = s; m.mu.Unlock() }

func (m *fakeManager) setCounts(pending, active int) {
	m.mu.Lock()
	m.pending, m.active = pending, active
	m.mu.Unlock()
}

// ---- fake discovery and peer server ----

type fakeDisc struct {
	mu        sync.Mutex
	peers     []discovery.Peer
	manual    []string
	added     []string
	removed   []string
	addErr    error
	announces int
	refreshes int
}

func (d *fakeDisc) Start(context.Context) error { return nil }
func (d *fakeDisc) Close() error                { return nil }
func (d *fakeDisc) Peers() []discovery.Peer {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.peers)
}
func (d *fakeDisc) Lookup(id string) (discovery.Peer, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, p := range d.peers {
		if p.Info.ID == id {
			return p, true
		}
	}
	return discovery.Peer{}, false
}
func (d *fakeDisc) AnnounceNow() { d.mu.Lock(); d.announces++; d.mu.Unlock() }
func (d *fakeDisc) Refresh()     { d.mu.Lock(); d.refreshes++; d.mu.Unlock() }
func (d *fakeDisc) AddManual(ctx context.Context, addr string) (discovery.Peer, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.added = append(d.added, addr)
	if d.addErr != nil {
		return discovery.Peer{}, d.addErr
	}
	return testPeer(addr), nil
}
func (d *fakeDisc) RemoveManual(addr string) {
	d.mu.Lock()
	d.removed = append(d.removed, addr)
	d.mu.Unlock()
}
func (d *fakeDisc) SetManual(addrs []string) {
	d.mu.Lock()
	d.manual = slices.Clone(addrs)
	d.mu.Unlock()
}
func (d *fakeDisc) Learn(protocol.DeviceInfo, string) {}
func (d *fakeDisc) Stats() discovery.Stats            { return discovery.Stats{UDPPort: 47474} }

func (d *fakeDisc) setPeers(p ...discovery.Peer) { d.mu.Lock(); d.peers = p; d.mu.Unlock() }

type fakeServer struct{}

func (fakeServer) Start(port int) (int, error) {
	if port == 0 {
		return 40000, nil
	}
	return port, nil
}
func (fakeServer) Close() error { return nil }

func testPeer(addr string) discovery.Peer {
	return discovery.Peer{
		Info: protocol.DeviceInfo{
			ID: testPeerID, Name: "Gaming PC", Platform: protocol.PlatformWindows, Kind: "laptop",
			Version: "1.0.0", Protocol: protocol.Version, Port: 47474, Receive: protocol.ReceiveEveryone,
		},
		Addrs:    []string{addr, "10.0.0.9:47474"},
		Source:   discovery.SourceBroadcast,
		LastSeen: time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC),
	}
}

// ---- test app ----

type testEnv struct {
	t    *testing.T
	a    *App
	mgr  *fakeManager
	disc *fakeDisc
	sys  *fakeSys
	out  *syncBuffer
	dir  string
	base string
	hc   *http.Client
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// newTestEnv starts an App with fake engine, discovery and OS integration. The UI
// server listens on an OS-assigned loopback port; nothing touches the network.
func newTestEnv(t *testing.T, mode Mode, tweak ...func(*Options, *fakeSys)) *testEnv {
	t.Helper()
	return newTestEnvWith(t, mode, nil, tweak...)
}

// newTestEnvWith is newTestEnv with the transfer engine that engine makes for the app
// (nil: a fakeManager in testEnv.mgr).
func newTestEnvWith(t *testing.T, mode Mode, engine func(a *App) transferAPI, tweak ...func(*Options, *fakeSys)) *testEnv {
	t.Helper()
	dir := t.TempDir()
	sys := newFakeSys()
	out := &syncBuffer{}
	opts := Options{
		ConfigDir:   dir,
		Mode:        mode,
		NoWindow:    true,
		Port:        AnyPort,
		UIPort:      AnyPort,
		Name:        "Test Mac",
		DownloadDir: filepath.Join(dir, "Downloads"),
		Stdout:      out,
		Stderr:      io.Discard,
		Stdin:       strings.NewReader(""),
	}
	for _, fn := range tweak {
		fn(&opts, sys)
	}
	opts.sys = sys.funcs()
	a, err := newBase(opts)
	if err != nil {
		t.Fatal(err)
	}
	if sys.goos != "" {
		a.goos = sys.goos
	}
	mgr, disc := newFakeManager(), &fakeDisc{}
	a.selfID, a.mgr, a.disc, a.server = testSelfID, mgr, disc, fakeServer{}
	if engine != nil {
		a.mgr, mgr = engine(a), nil
	}
	a.discPort = a.configuredPort()
	a.localAddrs = func() []discovery.InterfaceAddr {
		return []discovery.InterfaceAddr{{Name: "en0", IP: "192.168.1.23", Prefix: 24, Broadcast: "192.168.1.255"}}
	}
	a.share.bindHost, a.share.listenPort, a.share.skipSelf = "127.0.0.1", 0, true
	a.share.sourceDir = filepath.Join(dir, "installers")
	if err := a.start(); err != nil {
		_ = a.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	return &testEnv{
		t: t, a: a, mgr: mgr, disc: disc, sys: sys, out: out, dir: dir,
		base: fmt.Sprintf("http://127.0.0.1:%d", a.uiPort),
		hc:   &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: 10 * time.Second},
	}
}

// request performs an HTTP request; opts can adjust it before sending.
func (e *testEnv) request(method, path string, body any, opts ...func(*http.Request)) (int, []byte, http.Header) {
	e.t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		rd = strings.NewReader(b)
	case []byte:
		rd = bytes.NewReader(b)
	default:
		data, err := json.Marshal(b)
		if err != nil {
			e.t.Fatal(err)
		}
		rd = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, e.base+path, rd)
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set(tokenHeader, e.a.token)
	for _, o := range opts {
		o(req)
	}
	resp, err := e.hc.Do(req)
	if err != nil {
		e.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		e.t.Fatal(err)
	}
	return resp.StatusCode, data, resp.Header
}

// call performs a request that must return want, decoding the JSON body into out.
func (e *testEnv) call(method, path string, body any, want int, out any) {
	e.t.Helper()
	code, data, _ := e.request(method, path, body)
	if code != want {
		e.t.Fatalf("%s %s = %d %s, want %d", method, path, code, data, want)
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			e.t.Fatalf("%s %s: decoding %s: %v", method, path, data, err)
		}
	}
}

func noToken(r *http.Request) { r.Header.Del(tokenHeader) }

func withHeader(k, v string) func(*http.Request) { return func(r *http.Request) { r.Header.Set(k, v) } }

func withHost(h string) func(*http.Request) { return func(r *http.Request) { r.Host = h } }

// eventually polls cond for up to 5 s.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// sseStream reads raw SSE frames from the local API.
type sseStream struct {
	resp *http.Response
	br   *bufio.Reader
}

func (e *testEnv) openEvents(ctx context.Context) *sseStream {
	e.t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, e.base+"/api/local/events?token="+e.a.token, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	hc := &http.Client{Transport: &http.Transport{Proxy: nil}}
	resp, err := hc.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		e.t.Fatalf("events status %d", resp.StatusCode)
	}
	s := &sseStream{resp: resp, br: bufio.NewReader(resp.Body)}
	e.t.Cleanup(func() { resp.Body.Close() })
	return s
}

// next returns the next event (name, data) or, for a comment block, ("", comment).
func (s *sseStream) next() (string, string, error) {
	var name, data, comment string
	for {
		line, err := s.br.ReadString('\n')
		if err != nil {
			return "", "", err
		}
		line = strings.TrimRight(line, "\r\n")
		switch {
		case line == "":
			if name != "" || data != "" {
				return name, data, nil
			}
			if comment != "" {
				return "", comment, nil
			}
		case strings.HasPrefix(line, ":"):
			comment = line
		case strings.HasPrefix(line, "event: "):
			name = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			data = strings.TrimPrefix(line, "data: ")
		}
	}
}

// nextNamed skips events until one called name arrives.
func (s *sseStream) nextNamed(t *testing.T, name string) string {
	t.Helper()
	for range 50 {
		n, d, err := s.next()
		if err != nil {
			t.Fatalf("waiting for %q: %v", name, err)
		}
		if n == name {
			return d
		}
	}
	t.Fatalf("event %q never arrived", name)
	return ""
}

// writeFile creates a file with content below dir.
func writeFile(t *testing.T, path, content string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}
