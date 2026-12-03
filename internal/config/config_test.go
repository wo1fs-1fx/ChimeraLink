package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"chimeralink/internal/protocol"
)

const (
	idA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	idB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func testDefaults(t *testing.T) Settings {
	t.Helper()
	d := Defaults()
	d.DeviceName = "Test Device"
	d.DownloadDir = filepath.Join(t.TempDir(), "Downloads")
	return d
}

func TestOpenCreatesFileWithDefaults(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cfg")
	defaults := testDefaults(t)
	st, err := Open(dir, defaults)
	if err != nil {
		t.Fatal(err)
	}
	got := st.Get()
	if got.DeviceName != "Test Device" || got.DownloadDir != defaults.DownloadDir {
		t.Fatalf("unexpected defaults: %+v", got)
	}
	if got.ReceiveMode != protocol.ReceiveEveryone || !got.AutoAcceptTrusted || !got.CopyTextToClipboard ||
		!got.OpenWindowOnRequest || !got.Notifications || got.LaunchAtLogin || got.FirstRunDone {
		t.Fatalf("unexpected default flags: %+v", got)
	}
	if got.TrustedDevices == nil || got.ManualPeers == nil {
		t.Fatal("lists must never be nil")
	}
	fi, err := os.Stat(filepath.Join(dir, FileName))
	if err != nil {
		t.Fatalf("config file not written: %v", err)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Fatalf("config mode = %v, want 0600", fi.Mode().Perm())
	}
}

func TestRoundTrip(t *testing.T) {
	dir := t.TempDir()
	defaults := testDefaults(t)
	st, err := Open(dir, defaults)
	if err != nil {
		t.Fatal(err)
	}
	newDir := filepath.Join(t.TempDir(), "Inbox")
	_, err = st.Update(func(s *Settings) {
		s.DeviceName = "  Gaming PC  "
		s.DownloadDir = newDir + string(filepath.Separator)
		s.ReceiveMode = protocol.ReceiveTrusted
		s.Notifications = false
		s.LaunchAtLogin = true
		s.FirstRunDone = true
		s.Port = 5000
		s.ManualPeers = []string{"192.168.1.40", "192.168.1.40:47474", " NAS.local "}
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Trust(TrustedDevice{ID: strings.ToUpper(idA), Name: "Laptop", Platform: protocol.PlatformWindows}); err != nil {
		t.Fatal(err)
	}

	st2, err := Open(dir, defaults)
	if err != nil {
		t.Fatal(err)
	}
	got := st2.Get()
	if got.DeviceName != "Gaming PC" || got.DownloadDir != newDir || got.ReceiveMode != protocol.ReceiveTrusted ||
		got.Notifications || !got.LaunchAtLogin || !got.FirstRunDone || got.Port != 5000 {
		t.Fatalf("round trip lost values: %+v", got)
	}
	wantPeers := []string{"192.168.1.40:47474", "nas.local:47474"}
	if strings.Join(got.ManualPeers, ",") != strings.Join(wantPeers, ",") {
		t.Fatalf("manual peers = %v, want %v", got.ManualPeers, wantPeers)
	}
	if len(got.TrustedDevices) != 1 || got.TrustedDevices[0].ID != idA || got.TrustedDevices[0].Name != "Laptop" ||
		got.TrustedDevices[0].AddedAt.IsZero() {
		t.Fatalf("trusted devices = %+v", got.TrustedDevices)
	}
	if !st2.IsTrusted(idA) || st2.IsTrusted(idB) {
		t.Fatal("IsTrusted mismatch")
	}
}

func TestUpdateValidation(t *testing.T) {
	st, err := Open(t.TempDir(), testDefaults(t))
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name string
		fn   func(*Settings)
		want string
	}{
		{"empty name", func(s *Settings) { s.DeviceName = " \t\n" }, "empty"},
		{"long name", func(s *Settings) { s.DeviceName = strings.Repeat("é", protocol.MaxDeviceNameRunes+1) }, "too long"},
		{"bad mode", func(s *Settings) { s.ReceiveMode = "sometimes" }, "receive mode"},
		{"relative dir", func(s *Settings) { s.DownloadDir = "Downloads" }, "absolute"},
		{"empty dir", func(s *Settings) { s.DownloadDir = "" }, "empty"},
		{"bad peer", func(s *Settings) { s.ManualPeers = []string{"not an address"} }, "not a valid address"},
		{"bad port", func(s *Settings) { s.ManualPeers = []string{"10.0.0.1:99999"} }, "invalid port"},
		{"bad trusted", func(s *Settings) { s.TrustedDevices = []TrustedDevice{{ID: "xyz"}} }, "invalid trusted"},
		{"bad ui port", func(s *Settings) { s.UIPort = 70000 }, "out of range"},
	}
	before := st.Get()
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := st.Update(tc.fn)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want containing %q", err, tc.want)
			}
		})
	}
	after := st.Get()
	b1, _ := json.Marshal(before)
	b2, _ := json.Marshal(after)
	if string(b1) != string(b2) {
		t.Fatal("failed updates must not change the settings")
	}
}

func TestCleanDeviceName(t *testing.T) {
	tests := []struct{ in, want string }{
		{"  Morgan's MacBook Pro ", "Morgan's MacBook Pro"},
		{"Gaming\x00 PC\n", "Gaming PC"},
		{"Evil\u202eexe.txt", "Evilexe.txt"},
		{"Café ☕", "Café ☕"},
		{strings.Repeat("x", protocol.MaxDeviceNameRunes), strings.Repeat("x", protocol.MaxDeviceNameRunes)},
	}
	for _, tc := range tests {
		got, err := CleanDeviceName(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("CleanDeviceName(%q) = %q, %v; want %q", tc.in, got, err, tc.want)
		}
	}
	if _, err := CleanDeviceName("\x01\x02"); err == nil {
		t.Error("only control characters must be rejected")
	}
}

func TestNormalizeManualPeer(t *testing.T) {
	ok := map[string]string{
		"192.168.1.40":       "192.168.1.40:47474",
		" 192.168.1.40:5000": "192.168.1.40:5000",
		"NAS.Local":          "nas.local:47474",
		"nas.local.:80":      "nas.local:80",
		"[::1]:9":            "[::1]:9",
		"fe80::1":            "[fe80::1]:47474",
	}
	for in, want := range ok {
		got, err := NormalizeManualPeer(in)
		if err != nil || got != want {
			t.Errorf("NormalizeManualPeer(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "  ", "a b", "host:0", "host:http", "http://x", "-bad.example", "x..y", strings.Repeat("a", 300)} {
		if got, err := NormalizeManualPeer(in); err == nil {
			t.Errorf("NormalizeManualPeer(%q) = %q, want error", in, got)
		}
	}
}

func TestUnknownFieldsAndBadValuesAreTolerated(t *testing.T) {
	dir := t.TempDir()
	defaults := testDefaults(t)
	raw := `{
	  "device_name": "Desk\u0007top",
	  "receive_mode": "bogus",
	  "download_dir": "relative/path",
	  "notifications": false,
	  "future_setting": {"x": 1},
	  "auto_accept_trusted": "yes",
	  "trusted_devices": [{"id": "` + idA + `", "name": "A"}, {"id": "nope"}],
	  "manual_peers": ["10.0.0.5", "bad peer", "10.0.0.5:47474"]
	}`
	if err := os.WriteFile(filepath.Join(dir, FileName), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := Open(dir, defaults)
	if err != nil {
		t.Fatal(err)
	}
	got := st.Get()
	if got.DeviceName != "Desktop" {
		t.Errorf("device name = %q", got.DeviceName)
	}
	if got.ReceiveMode != protocol.ReceiveEveryone || got.DownloadDir != defaults.DownloadDir {
		t.Errorf("invalid values not replaced by defaults: %+v", got)
	}
	if got.Notifications {
		t.Error("valid field lost")
	}
	if !got.AutoAcceptTrusted {
		t.Error("field with wrong type must keep its default")
	}
	if len(got.TrustedDevices) != 1 || got.TrustedDevices[0].ID != idA {
		t.Errorf("trusted = %+v", got.TrustedDevices)
	}
	if strings.Join(got.ManualPeers, ",") != "10.0.0.5:47474" {
		t.Errorf("manual = %v", got.ManualPeers)
	}
	if _, err := os.Stat(filepath.Join(dir, FileName+".bad")); err == nil {
		t.Error("a repairable file must not be treated as corrupt")
	}
}

func TestCorruptFileIsBackedUp(t *testing.T) {
	for name, content := range map[string]string{"garbage": "{not json", "array": "[1,2]", "empty": ""} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, FileName)
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			st, err := Open(dir, testDefaults(t))
			if err != nil {
				t.Fatal(err)
			}
			if st.Get().DeviceName != "Test Device" {
				t.Fatal("defaults not used")
			}
			bad, err := os.ReadFile(path + ".bad")
			if err != nil || string(bad) != content {
				t.Fatalf("backup = %q, %v", bad, err)
			}
			var s Settings
			data, _ := os.ReadFile(path)
			if err := json.Unmarshal(data, &s); err != nil {
				t.Fatalf("fresh config not written: %v", err)
			}
		})
	}
}

func TestOnChange(t *testing.T) {
	st, err := Open(t.TempDir(), testDefaults(t))
	if err != nil {
		t.Fatal(err)
	}
	var calls []string
	st.OnChange(func(old, cur Settings) {
		calls = append(calls, string(old.ReceiveMode)+"->"+string(cur.ReceiveMode))
	})
	if _, err := st.Update(func(s *Settings) { s.ReceiveMode = protocol.ReceiveOff }); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Update(func(s *Settings) { s.ReceiveMode = protocol.ReceiveOff }); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Update(func(s *Settings) { s.ReceiveMode = "bad" }); err == nil {
		t.Fatal("expected validation error")
	}
	if len(calls) != 1 || calls[0] != "everyone->off" {
		t.Fatalf("calls = %v", calls)
	}
}

func TestTrustUntrustAndManual(t *testing.T) {
	st, err := Open(t.TempDir(), testDefaults(t))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Trust(TrustedDevice{ID: "short"}); err == nil {
		t.Fatal("invalid ID must be rejected")
	}
	if err := st.Trust(TrustedDevice{ID: idA, Name: "Old"}); err != nil {
		t.Fatal(err)
	}
	added := st.Get().TrustedDevices[0].AddedAt
	if err := st.Trust(TrustedDevice{ID: idA, Name: "New\nName", Platform: "plan9"}); err != nil {
		t.Fatal(err)
	}
	got := st.Get().TrustedDevices
	if len(got) != 1 || got[0].Name != "NewName" || got[0].Platform != protocol.PlatformOther || !got[0].AddedAt.Equal(added) {
		t.Fatalf("trusted = %+v", got)
	}
	if err := st.Untrust(strings.ToUpper(idA)); err != nil || st.IsTrusted(idA) {
		t.Fatalf("untrust failed: %v", err)
	}
	if err := st.Untrust(idB); err != nil {
		t.Fatalf("untrusting an unknown device must succeed: %v", err)
	}

	if err := st.AddManual("10.1.2.3"); err != nil {
		t.Fatal(err)
	}
	if err := st.AddManual("10.1.2.3:47474"); err != nil {
		t.Fatal(err)
	}
	if err := st.AddManual("not valid!"); err == nil {
		t.Fatal("invalid manual address accepted")
	}
	if p := st.Get().ManualPeers; len(p) != 1 || p[0] != "10.1.2.3:47474" {
		t.Fatalf("manual = %v", p)
	}
	if err := st.RemoveManual("10.1.2.3"); err != nil || len(st.Get().ManualPeers) != 0 {
		t.Fatalf("remove manual: %v %v", err, st.Get().ManualPeers)
	}
}

func TestPolicy(t *testing.T) {
	st, err := Open(t.TempDir(), testDefaults(t))
	if err != nil {
		t.Fatal(err)
	}
	p := st.Policy()
	dir := p.DownloadDir()
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		t.Fatalf("DownloadDir did not create %s: %v", dir, err)
	}
	if p.ReceiveMode() != protocol.ReceiveEveryone || !p.AutoAcceptTrusted() || p.IsTrusted(idB) {
		t.Fatal("unexpected policy values")
	}
	if err := p.Trust(protocol.DeviceInfo{ID: idB, Name: "Phone", Platform: protocol.PlatformLinux}); err != nil {
		t.Fatal(err)
	}
	if !p.IsTrusted(idB) {
		t.Fatal("Trust did not persist")
	}
}

func TestInvalidDefaults(t *testing.T) {
	d := Defaults()
	d.DownloadDir = "relative"
	if _, err := Open(t.TempDir(), d); err == nil {
		t.Fatal("relative default download dir must be rejected")
	}
	d.DownloadDir = t.TempDir()
	d.DeviceName = "\x00"
	st, err := Open(t.TempDir(), d)
	if err != nil {
		t.Fatal(err)
	}
	if st.DeviceName() != FallbackDeviceName {
		t.Fatalf("name = %q", st.DeviceName())
	}
}

func TestConcurrentUpdates(t *testing.T) {
	st, err := Open(t.TempDir(), testDefaults(t))
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	last := 0
	st.OnChange(func(old, cur Settings) {
		mu.Lock()
		defer mu.Unlock()
		last = len(cur.ManualPeers)
	})
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			if err := st.AddManual("10.0.0." + string(rune('0'+i%10)) + string(rune('0'+i/10))); err != nil {
				t.Error(err)
			}
			_ = st.Get()
			_ = st.IsTrusted(idA)
		})
	}
	wg.Wait()
	if n := len(st.Get().ManualPeers); n != 20 || last != 20 {
		t.Fatalf("manual peers = %d, last notification saw %d", n, last)
	}
}

func TestWriteFileAtomicLeavesNoTempFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "x.json")
	for i := range 3 {
		if err := WriteFileAtomic(path, []byte{byte('a' + i)}, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("leftover files: %v", entries)
	}
	if data, _ := os.ReadFile(path); string(data) != "c" {
		t.Fatalf("content = %q", data)
	}
}
