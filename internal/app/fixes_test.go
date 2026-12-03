package app

import (
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"chimeralink/internal/config"
	"chimeralink/internal/discovery"
	"chimeralink/internal/platform"
	"chimeralink/internal/protocol"
	"chimeralink/internal/transfer"
)

// ---- received text never reaches stdout, stderr or the log ----

func TestReceivedTextNeverLogged(t *testing.T) {
	const secret = "pw=Hunter2! otpauth 482913" // 26 characters
	for _, tc := range []struct {
		name      string
		session   bool // the core can reach the desktop (copies itself)
		companion bool // a desktop companion is connected (it copies)
		want      string
	}{
		{"desktop session", true, false, "Text from Gaming PC (26 characters), copied to the clipboard\n"},
		{"service without a session", false, false, "Text from Gaming PC (26 characters)\n"},
		{"desktop companion", false, true, "Text from Gaming PC (26 characters), copied to the clipboard\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stderr syncBuffer
			e := newTestEnv(t, ModeHeadless, func(o *Options, s *fakeSys) { o.Stderr = &stderr; s.session = tc.session })
			var desk *sseStream
			if tc.companion {
				desk = e.openDesktopEvents(t.Context())
				desk.nextNamed(t, "hello")
				eventually(t, "companion", func() bool { return e.a.hub.desktopCount() == 1 })
			}
			push(e.a, textDoneSnap(secret), transfer.StatePending)
			eventually(t, "printed line", func() bool { return strings.Contains(e.out.String(), "Text from Gaming PC (") })
			if got := e.out.String(); got != tc.want {
				t.Errorf("stdout = %q, want %q", got, tc.want)
			}
			// Notifications carry the length only (on Linux their text ends up on
			// notify-send's command line).
			if tc.companion {
				var n shellNotify
				if d, _ := desk.collect(t, "notify"); json.Unmarshal([]byte(d), &n) != nil || n.Body != "26 characters – copied to the clipboard" {
					t.Errorf("notify event = %s", d)
				}
			} else if tc.session {
				eventually(t, "notification", func() bool { return len(e.sys.snapshot().notes) == 1 })
				if n := e.sys.snapshot().notes[0]; n.Title != "Text from Gaming PC" || n.Body != "26 characters – copied to the clipboard" {
					t.Errorf("notification = %+v", n)
				}
			}
			eventually(t, "notification log line", func() bool { return strings.Contains(stderr.String(), "notification: Text from Gaming PC") })
			_ = e.a.Close()
			logData, err := os.ReadFile(filepath.Join(e.dir, logFileName))
			if err != nil {
				t.Fatal(err)
			}
			for name, out := range map[string]string{"stdout": e.out.String(), "stderr": stderr.String(), "chimeralink.log": string(logData)} {
				for _, part := range []string{"Hunter2", "482913", "pw="} {
					if strings.Contains(out, part) {
						t.Errorf("%s contains the received text (%q):\n%s", name, part, out)
					}
				}
			}
			if !strings.Contains(string(logData), "notification: Text from Gaming PC\n") {
				t.Errorf("the notification log line must be the title only:\n%s", logData)
			}
		})
	}
}

func TestHeadlessNotificationLogsTitleOnly(t *testing.T) {
	var stderr syncBuffer
	e := newTestEnv(t, ModeHeadless, func(o *Options, _ *fakeSys) { o.Stderr = &stderr })
	failed := snap(transfer.Incoming, protocol.KindFiles, transfer.StateFailed)
	failed.Reason = "secret-looking reason"
	push(e.a, failed, transfer.StateTransferring)
	eventually(t, "log line", func() bool {
		return strings.Contains(stderr.String(), "notification: Couldn't receive from Gaming PC\n")
	})
	if strings.Contains(stderr.String(), "secret-looking reason") {
		t.Fatalf("the notification body was logged: %q", stderr.String())
	}
}

// ---- the OS login item is the truth ----

// loginItemEnv starts a Linux-rules core whose OS login item exists (item) and whose
// stored launch_at_login is stored.
func loginItemEnv(t *testing.T, mode Mode, goos string, item, stored bool) *testEnv {
	t.Helper()
	return newTestEnv(t, mode, func(o *Options, s *fakeSys) {
		s.goos, s.loginItem = goos, item
		if stored {
			st, err := config.Open(o.ConfigDir, DefaultSettings())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := st.Update(func(c *config.Settings) { c.LaunchAtLogin = true }); err != nil {
				t.Fatal(err)
			}
		}
	})
}

func (e *testEnv) settingsView() SettingsView {
	e.t.Helper()
	var st State
	e.call("GET", "/api/local/state", nil, 200, &st)
	return st.Settings
}

func TestLoginItemFromInstallTurnsSettingOn(t *testing.T) {
	for _, mode := range []Mode{ModeHeadless, ModeBrowser} {
		t.Run(string(mode), func(t *testing.T) {
			e := loginItemEnv(t, mode, "linux", true, false) // `chimeralink install` added the login item
			if !e.settingsView().LaunchAtLogin {
				t.Fatal("after startup the settings must say launch_at_login: true")
			}
			if s := e.sys.snapshot(); len(s.loginCalls) != 0 || !s.loginItem {
				t.Fatalf("the login item must be left alone: %+v", s.loginCalls)
			}
		})
	}
}

func TestLoginItemReRegisteredInEveryMode(t *testing.T) {
	for _, mode := range []Mode{ModeHeadless, ModeBrowser} {
		t.Run(string(mode), func(t *testing.T) {
			e := loginItemEnv(t, mode, "linux", false, true) // the setting is on, the item is missing
			if s := e.sys.snapshot(); !slices.Equal(s.loginCalls, []bool{true}) || !s.loginItem {
				t.Fatalf("login calls = %v", s.loginCalls)
			}
			if !e.settingsView().LaunchAtLogin {
				t.Fatal("setting changed")
			}
		})
	}
}

func TestFirstRunOptOutRemovesLoginItem(t *testing.T) {
	e := loginItemEnv(t, ModeHeadless, "linux", true, false)
	var resp firstRunResponse
	e.call("POST", "/api/local/first-run", map[string]any{"device_name": "ubuntu", "launch_at_login": false}, 200, &resp)
	if s := e.sys.snapshot(); !slices.Equal(s.loginCalls, []bool{false}) || s.loginItem {
		t.Fatalf("login item %v, calls %v: unticking at first run must remove it", s.loginItem, s.loginCalls)
	}
	if v := e.settingsView(); v.LaunchAtLogin {
		t.Fatal("settings still say launch_at_login: true")
	}
	if len(resp.Notes) != 0 {
		t.Fatalf("notes = %v", resp.Notes)
	}
}

func TestFirstRunKeepsWantedLoginItem(t *testing.T) {
	e := loginItemEnv(t, ModeHeadless, "linux", true, false)
	e.call("POST", "/api/local/first-run", map[string]any{"device_name": "ubuntu", "launch_at_login": true}, 200, nil)
	if s := e.sys.snapshot(); len(s.loginCalls) != 0 || !s.loginItem || !e.a.store.Get().LaunchAtLogin {
		t.Fatalf("item %v, calls %v, stored %v", s.loginItem, s.loginCalls, e.a.store.Get().LaunchAtLogin)
	}
}

func TestFirstRunSelfInstallOptOutRemovesLoginItem(t *testing.T) {
	e := newTestEnv(t, ModeBrowser, func(o *Options, s *fakeSys) {
		s.goos, s.loginItem = "linux", true
		s.installed, s.location = false, "/home/u/.local/bin/chimeralink"
		s.selfInstall = platform.InstallResult{Installed: []string{"copied"}, Relaunch: "/home/u/.local/bin/chimeralink"}
	})
	var resp firstRunResponse
	e.call("POST", "/api/local/first-run", map[string]any{"device_name": "Laptop", "launch_at_login": false, "self_install": true}, 200, &resp)
	if !resp.Relaunching {
		t.Fatalf("resp = %+v", resp)
	}
	snap := e.sys.snapshot()
	if !slices.Equal(snap.loginCalls, []bool{false}) || snap.loginItem || len(snap.installOpts) != 1 || snap.installOpts[0].Autostart {
		t.Fatalf("calls %v, item %v, install options %+v", snap.loginCalls, snap.loginItem, snap.installOpts)
	}
	if e.a.store.Get().LaunchAtLogin {
		t.Fatal("stored launch_at_login must be false")
	}
}

func TestPatchOffRemovesLoginItem(t *testing.T) {
	e := loginItemEnv(t, ModeHeadless, "linux", false, false)
	e.sys.mu.Lock()
	e.sys.loginItem = true // added while the core runs; the stored flag is still false
	e.sys.mu.Unlock()
	var v SettingsView
	e.call("PATCH", "/api/local/settings", map[string]any{"launch_at_login": false}, 200, &v)
	if s := e.sys.snapshot(); !slices.Equal(s.loginCalls, []bool{false}) || s.loginItem || v.LaunchAtLogin {
		t.Fatalf("item %v, calls %v, view %v", s.loginItem, s.loginCalls, v.LaunchAtLogin)
	}
	// Turning it on when the OS already has it changes only the setting.
	e.sys.mu.Lock()
	e.sys.loginItem = true
	e.sys.mu.Unlock()
	e.call("PATCH", "/api/local/settings", map[string]any{"launch_at_login": true}, 200, &v)
	if s := e.sys.snapshot(); len(s.loginCalls) != 1 || !v.LaunchAtLogin {
		t.Fatalf("calls %v, view %v", s.loginCalls, v.LaunchAtLogin)
	}
}

func TestMacShellLoginItemUntouched(t *testing.T) {
	e := loginItemEnv(t, ModeShell, "darwin", true, false)
	time.Sleep(50 * time.Millisecond)
	if e.a.store.Get().LaunchAtLogin {
		t.Fatal("the macOS shell owns the login item: the stored flag must not follow the OS")
	}
	e.call("PATCH", "/api/local/settings", map[string]any{"launch_at_login": false}, 200, nil)
	e.call("PATCH", "/api/local/settings", map[string]any{"launch_at_login": true}, 200, nil)
	if !e.a.store.Get().LaunchAtLogin {
		t.Fatal("the shell's choice must still be stored")
	}
	// First-run leaves the flag to the shell too.
	e.call("POST", "/api/local/first-run", map[string]any{"device_name": "Mac", "launch_at_login": false}, 200, nil)
	if s := e.sys.snapshot(); len(s.loginCalls) != 0 || !s.loginItem || !e.a.store.Get().LaunchAtLogin {
		t.Fatalf("shell mode changed the login item: calls %v, stored %v", s.loginCalls, e.a.store.Get().LaunchAtLogin)
	}
}

// ---- a CLI watcher is not a UI window ----

func TestCLIEventStreamIsNotAWindow(t *testing.T) {
	e := newTestEnv(t, ModeHeadless)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	desk := e.openDesktopEvents(ctx)
	desk.nextNamed(t, "hello")

	c := NewLocalClient(e.a.uiPort, e.a.token) // as `chimeralink send --to` watches its transfer
	defer c.Close()
	hello := make(chan struct{})
	ended := make(chan error, 1)
	go func() {
		ended <- c.Events(ctx, func(name string, _ []byte) error {
			if name == "hello" {
				close(hello)
			}
			return nil
		})
	}()
	select {
	case <-hello:
	case err := <-ended:
		t.Fatalf("CLI stream: %v", err)
	}
	eventually(t, "desktop counted", func() bool { return e.a.hub.desktopCount() == 1 })
	e.a.hub.mu.Lock()
	streams := len(e.a.hub.clients)
	e.a.hub.mu.Unlock()
	if streams != 2 || e.a.hub.clientCount() != 0 || !e.a.hub.lastConnectTime().IsZero() {
		t.Fatalf("streams %d, windows %d, last window connect %v", streams, e.a.hub.clientCount(), e.a.hub.lastConnectTime())
	}

	e.a.show() // an incoming request with open_window_on_request
	e.a.hub.publish("marker", struct{}{})
	if _, seen := desk.collect(t, "marker"); !slices.Contains(seen, "show") || slices.Contains(seen, "attention") {
		t.Fatalf("the desktop companion must get show while a CLI watcher is connected, saw %v", seen)
	}
}

// ---- a browser send may be as large as an offer ----

func TestSendBrowserLargeManifest(t *testing.T) {
	e := newTestEnv(t, ModeHeadless)
	const n = 60000
	files := make([]protocol.FileEntry, 0, n+300)
	for d := range n / 200 {
		files = append(files, protocol.FileEntry{Path: fmt.Sprintf("Photos/2024-%03d", d), Dir: true})
	}
	for i := range n {
		files = append(files, protocol.FileEntry{Path: fmt.Sprintf("Photos/2024-%03d/IMG_%05d.jpg", i/200, i), Size: 2345678, ModTime: 1733140800000})
	}
	body, err := json.Marshal(map[string]any{"peer_id": testPeerID, "files": files})
	if err != nil {
		t.Fatal(err)
	}
	if len(body) <= maxJSONBody {
		t.Fatalf("the manifest (%d bytes) must exceed the 4 MiB limit of the other endpoints", len(body))
	}
	var resp sendResponse
	e.call("POST", "/api/local/send-browser", body, 200, &resp)
	e.mgr.mu.Lock()
	sends := slices.Clone(e.mgr.browserSends)
	e.mgr.mu.Unlock()
	if resp.TransferID != testXferID || !slices.Equal(sends, []int{len(files)}) {
		t.Fatalf("send = %+v, manager got %v", resp, sends)
	}

	// Beyond protocol.MaxOfferBytes: 413 with advice.
	huge := `{"peer_id":"` + testPeerID + `","files":[{"path":"` + strings.Repeat("a", protocol.MaxOfferBytes) + `"}]}`
	code, data, _ := e.request("POST", "/api/local/send-browser", huge)
	var er struct{ Error string }
	if code != 413 || json.Unmarshal(data, &er) != nil || !strings.Contains(er.Error, "chimeralink send --to") {
		t.Fatalf("huge manifest = %d %.200s", code, data)
	}
	// Other endpoints keep 4 MiB.
	if code, _, _ := e.request("POST", "/api/local/stage", `{"paths":["`+strings.Repeat("a", maxJSONBody)+`"]}`); code != 413 {
		t.Fatalf("stage with a 4 MiB body = %d, want 413", code)
	}
}

// ---- Env.Instance ----

func TestEnvInstance(t *testing.T) {
	e1, e2 := newTestEnv(t, ModeHeadless), newTestEnv(t, ModeBrowser)
	var raw struct {
		Env map[string]any `json:"env"`
	}
	e1.call("GET", "/api/local/state", nil, 200, &raw)
	inst, _ := raw.Env["instance"].(string)
	if b, err := hex.DecodeString(inst); err != nil || len(b) != 8 || strings.ToLower(inst) != inst {
		t.Fatalf("env.instance = %v", raw.Env["instance"])
	}
	if e1.a.env().Instance != inst || e1.a.State().Env.Instance != inst {
		t.Fatal("env.instance must stay the same for the life of the core")
	}
	if e2.a.env().Instance == inst {
		t.Fatal("two cores share an instance")
	}
}

// ---- the companion ignores stale snapshots ----

func TestCompanionIgnoresStaleTransferSnapshots(t *testing.T) {
	core := newFakeCore(t)
	id := strings.Repeat("7a", 16)
	newer := pendingRequest(id)
	newer.State, newer.Rev = transfer.StateTransferring, 7
	core.update(func(st *State) { st.Transfers = []transfer.Snapshot{newer} }) // the hello is newer...
	r := startCompanion(t, core, true)
	eventually(t, "busy", func() bool { return strings.HasPrefix(r.desk.tray.status(), "ChimeraLink — transferring") })

	// ...than events that were queued before it: an older snapshot and the request
	// notification of the then-pending transfer.
	stale := pendingRequest(id)
	stale.Rev = 5
	core.push("transfer", stale)
	core.push("notify", notifyRequest(id))
	s := core.settings()
	s.ReceiveMode = protocol.ReceiveTrusted
	core.push("settings", s) // marker: processed after the two
	eventually(t, "marker", func() bool {
		r.desk.tray.mu.Lock()
		defer r.desk.tray.mu.Unlock()
		return r.desk.tray.modes[len(r.desk.tray.modes)-1] == protocol.ReceiveTrusted
	})
	time.Sleep(100 * time.Millisecond)
	r.c.mu.Lock()
	tracked, requests := r.c.transfers[id], len(r.c.requests)
	r.c.mu.Unlock()
	if tracked.state != transfer.StateTransferring || tracked.rev != 7 || requests != 0 {
		t.Fatalf("tracked %+v, open requests %d", tracked, requests)
	}
	if _, asked, _, _, _, _ := r.desk.get(); len(asked) != 0 {
		t.Fatalf("a request notification for a decided transfer: %+v", asked)
	}
	if st := r.desk.tray.status(); !strings.HasPrefix(st, "ChimeraLink — transferring") {
		t.Fatalf("tooltip = %q", st)
	}

	// Newer snapshots apply; one without a revision is never stale.
	done := newer
	done.State, done.Rev = transfer.StateDone, 9
	core.push("transfer", done)
	eventually(t, "done", func() bool { return strings.Contains(r.desk.tray.status(), "trusted devices only") })
	again := newer
	again.Rev = 0
	core.push("transfer", again)
	eventually(t, "rev 0 applied", func() bool { return strings.HasPrefix(r.desk.tray.status(), "ChimeraLink — transferring") })
}

// ---- discovery is signed with the identity key ----

func TestDiscoverySignedWithIdentityKey(t *testing.T) {
	for _, ephemeral := range []bool{false, true} {
		t.Run(fmt.Sprintf("ephemeral=%v", ephemeral), func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "chimeralink")
			o := fullCoreOptions(t, dir)
			if ephemeral {
				o = ephemeralOptions(t, dir)
			}
			var got discovery.Options
			calls := 0
			o.newDiscovery = func(d discovery.Options) discoveryAPI { got, calls = d, calls+1; return &fakeDisc{} }
			a, err := New(o)
			if err != nil {
				t.Fatal(err)
			}
			defer a.Close()
			if calls != 1 || got.Signer == nil {
				t.Fatalf("discovery created %d times, signer %v", calls, got.Signer)
			}
			der, err := x509.MarshalPKIXPublicKey(got.Signer.Public())
			if err != nil {
				t.Fatal(err)
			}
			if sum := sha256.Sum256(der); hex.EncodeToString(sum[:]) != a.SelfID() || got.Self().ID != a.SelfID() {
				t.Fatalf("the signer's key is not the identity key of %s", a.SelfID())
			}
			digest := sha256.Sum256([]byte("chimeralink-announce-v1\nannounce\n0\n1\n{}"))
			sig, err := got.Signer.Sign(rand.Reader, digest[:], nil)
			if err != nil || !ecdsa.VerifyASN1(got.Signer.Public().(*ecdsa.PublicKey), digest[:], sig) {
				t.Fatalf("signing: %v", err)
			}
		})
	}
}

// ---- summaries count every item ----

func TestRequestSummaryUsesItemCount(t *testing.T) {
	e := newTestEnv(t, ModeHeadless)
	s := snap(transfer.Incoming, protocol.KindFiles, transfer.StatePending)
	s.Items, s.ItemCount, s.FileCount = manyItems(50), 120, 120
	push(e.a, s, "")
	eventually(t, "notification", func() bool { return len(e.sys.snapshot().notes) == 1 })
	if n := e.sys.snapshot().notes[0]; n.Body != "Gaming PC wants to send you 120 items" {
		t.Fatalf("notification = %q", n.Body)
	}
	eventually(t, "printed request", func() bool { return strings.Contains(e.out.String(), "Gaming PC wants to send you 120 items (1.0 MB)") })
}
