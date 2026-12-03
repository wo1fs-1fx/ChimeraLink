package platform

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"
	"unicode/utf8"

	"chimeralink/internal/protocol"
)

func TestEncodePowerShell(t *testing.T) {
	// Vector from `powershell.exe -?` (the -EncodedCommand example).
	if got, want := encodePowerShell(`dir "c:\program files" `), "ZABpAHIAIAAiAGMAOgBcAHAAcgBvAGcAcgBhAG0AIABmAGkAbABlAHMAIgAgAA=="; got != want {
		t.Fatalf("encodePowerShell = %q, want %q", got, want)
	}
	// Non-BMP characters must become surrogate pairs.
	if got, want := encodePowerShell(`Write-Utf8 "é ✓ 😀"`), "VwByAGkAdABlAC0AVQB0AGYAOAAgACIA6QAgABMnIAA92ADeIgA="; got != want {
		t.Fatalf("encodePowerShell(unicode) = %q, want %q", got, want)
	}
	// Round trip of every script we ship.
	for name, script := range psScripts() {
		raw, err := base64.StdEncoding.DecodeString(encodePowerShell(script))
		if err != nil || len(raw)%2 != 0 {
			t.Fatalf("%s: bad encoding: %v", name, err)
		}
		units := make([]uint16, len(raw)/2)
		for i := range units {
			units[i] = binary.LittleEndian.Uint16(raw[2*i:])
		}
		if got := string(utf16.Decode(units)); got != script {
			t.Fatalf("%s: round trip mismatch", name)
		}
	}
}

// psScripts returns every PowerShell script (wrapped as it is executed, except the
// elevated firewall script which runs unwrapped).
func psScripts() map[string]string {
	wrap := func(s string) string { return psPrologue + s + psEpilogue }
	return map[string]string{
		"toast":         wrap(psToast),
		"setClipboard":  wrap(psSetClipboard),
		"getClipboard":  wrap(psGetClipboard),
		"pickFiles":     wrap(psPickFiles),
		"pickFolder":    wrap(psPickFolder),
		"netProfiles":   wrap(psNetProfiles),
		"shortcuts":     wrap(psShortcuts),
		"firewallOuter": wrap(psFirewallOuter),
		"firewallInner": psFirewallInner,
		"deleteAfter":   wrap(psDeleteAfterExit),
	}
}

func TestPowerShellScriptsStructure(t *testing.T) {
	for name, s := range psScripts() {
		if strings.ContainsRune(s, '`') {
			t.Errorf("%s: contains a backtick", name)
		}
		for _, pair := range [][2]string{{"{", "}"}, {"(", ")"}, {"[", "]"}} {
			if o, c := strings.Count(s, pair[0]), strings.Count(s, pair[1]); o != c {
				t.Errorf("%s: unbalanced %s%s: %d vs %d", name, pair[0], pair[1], o, c)
			}
		}
		if strings.Count(s, "'")%2 != 0 || strings.Count(s, `"`)%2 != 0 {
			t.Errorf("%s: unbalanced quotes", name)
		}
	}
	// powershell.exe reads all of a redirected stdin as pipeline input before running a
	// command that mentions $input, which would starve psSetClipboard's raw stdin read.
	inputVar := regexp.MustCompile(`(?i)\$input\b`)
	for name, s := range psScripts() {
		if inputVar.MatchString(s) {
			t.Errorf("%s: uses $input", name)
		}
	}
	for _, s := range []string{psToast, psPickFiles, psPickFolder, psShortcuts, psFirewallOuter, psDeleteAfterExit} {
		if !strings.Contains(s, "$env:CHIMERALINK_") {
			t.Errorf("script without environment input: %.40q", s)
		}
	}
}

func TestFirewallInnerFitsCommandLine(t *testing.T) {
	// The elevated script travels on the command line of a ShellExecute "runas"
	// launch; keep it well below 2048 characters even for a long install path.
	exe := `C:\Users\` + strings.Repeat("x", 60) + `\AppData\Local\Programs\ChimeraLink\ChimeraLink.exe`
	inner := strings.Replace(psFirewallInner, "{{EXE_B64}}", base64.StdEncoding.EncodeToString([]byte(exe)), 1)
	if strings.Contains(inner, "{{") {
		t.Fatal("placeholder not replaced")
	}
	args := strings.Join([]string{"-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-EncodedCommand", encodePowerShell(inner)}, " ")
	if len(args) > 1900 {
		t.Fatalf("elevated command line is %d characters", len(args))
	}
}

func TestPowerShellArgs(t *testing.T) {
	args := powerShellArgs("Write-Utf8 'x'", true)
	want := []string{"-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-OutputFormat", "Text", "-STA", "-EncodedCommand"}
	if !slices.Equal(args[:len(want)], want) || len(args) != len(want)+1 {
		t.Fatalf("powerShellArgs = %q", args)
	}
	if slices.Contains(powerShellArgs("x", false), "-STA") {
		t.Fatal("-STA without sta")
	}
}

func TestMarkupEscape(t *testing.T) {
	if got, want := markupEscape(`<b>Tom & "Jerry"</b>`), `&lt;b&gt;Tom &amp; "Jerry"&lt;/b&gt;`; got != want {
		t.Fatalf("markupEscape = %q, want %q", got, want)
	}
}

func TestSanitizeText(t *testing.T) {
	tests := []struct {
		in   string
		max  int
		want string
	}{
		{"  hello\x00 world\x07  ", 0, "hello world"},
		{"a\r\nb\rc\u2028d", 0, "a\nb\nc\nd"},
		{"evil\u202Etxt.exe", 0, "eviltxt.exe"},
		{"iso\u2066late\u2069", 0, "isolate"},
		{"bad\xffutf8", 0, "bad\uFFFDutf8"},
		{"tab\there", 0, "tab\there"},
		{"c1\u0085ctl", 0, "c1ctl"},
		{"abcdef", 4, "abc…"},
		{"abcd", 4, "abcd"},
		{"😀😀😀", 2, "😀…"},
	}
	for _, tt := range tests {
		if got := sanitizeText(tt.in, tt.max); got != tt.want {
			t.Errorf("sanitizeText(%q, %d) = %q, want %q", tt.in, tt.max, got, tt.want)
		}
	}
}

func TestTruncateRunes(t *testing.T) {
	for _, tt := range []struct {
		in   string
		max  int
		want string
	}{
		{"", 3, ""}, {"ab", 1, "…"}, {"a", 1, "a"}, {"héllo", 3, "hé…"}, {"héllo", 5, "héllo"}, {"héllo", 0, "héllo"},
	} {
		got := truncateRunes(tt.in, tt.max)
		if got != tt.want {
			t.Errorf("truncateRunes(%q, %d) = %q, want %q", tt.in, tt.max, got, tt.want)
		}
		if tt.max > 0 && utf8.RuneCountInString(got) > tt.max {
			t.Errorf("truncateRunes(%q, %d) too long: %q", tt.in, tt.max, got)
		}
	}
}

func TestSingleLine(t *testing.T) {
	if got := singleLine(" a\n\tb   c "); got != "a b c" {
		t.Fatalf("singleLine = %q", got)
	}
}

func TestCleanDeviceName(t *testing.T) {
	if got := cleanDeviceName(" \x01 "); got != fallbackDeviceName {
		t.Fatalf("empty name = %q", got)
	}
	if got := cleanDeviceName("Morgan's\nMacBook"); got != "Morgan's MacBook" {
		t.Fatalf("cleanDeviceName = %q", got)
	}
	long := cleanDeviceName(strings.Repeat("é", 100))
	if n := utf8.RuneCountInString(long); n != protocol.MaxDeviceNameRunes {
		t.Fatalf("long name has %d runes", n)
	}
}

func TestFileURI(t *testing.T) {
	got := fileURI("/home/ann/My Files,v2/naïve&\"x\".txt")
	want := "file:///home/ann/My%20Files%2Cv2/na%C3%AFve%26%22x%22.txt"
	if got != want {
		t.Fatalf("fileURI = %q, want %q", got, want)
	}
}

func TestSplitLinesAndUnescape(t *testing.T) {
	if got := splitLines([]byte("a\r\n\r\nb\r\n"), true); !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("splitLines(stripCR) = %q", got)
	}
	if got := splitLines([]byte("a\r\nb \n"), false); !slices.Equal(got, []string{"a\r", "b "}) {
		t.Fatalf("splitLines = %q", got)
	}
	if got := unescapeLine(`/a\\b\nc\rd\x`); got != "/a\\b\nc\rd\\x" {
		t.Fatalf("unescapeLine = %q", got)
	}
}

func TestEnvFileValue(t *testing.T) {
	data := []byte("# machine-info\nPRETTY_HOSTNAME=\"Morgan's \\\"Lab\\\" PC\"\nCHASSIS=laptop\nDEPLOYMENT='prod env'\nPRETTY_HOSTNAME_X=no\n")
	if got := envFileValue(data, "PRETTY_HOSTNAME"); got != `Morgan's "Lab" PC` {
		t.Errorf("PRETTY_HOSTNAME = %q", got)
	}
	if got := envFileValue(data, "CHASSIS"); got != "laptop" {
		t.Errorf("CHASSIS = %q", got)
	}
	if got := envFileValue(data, "DEPLOYMENT"); got != "prod env" {
		t.Errorf("DEPLOYMENT = %q", got)
	}
	if got := envFileValue(data, "LOCATION"); got != "" {
		t.Errorf("LOCATION = %q", got)
	}
}

func TestParseUserDirs(t *testing.T) {
	const home = "/home/ann"
	tests := []struct {
		name, content, want string
	}{
		{"home relative", "XDG_DOWNLOAD_DIR=\"$HOME/Downloads\"\n", "/home/ann/Downloads"},
		{"localized", "# comment\nXDG_DESKTOP_DIR=\"$HOME/Schreibtisch\"\nXDG_DOWNLOAD_DIR=\"$HOME/Herunterladen\"\n", "/home/ann/Herunterladen"},
		{"absolute", "XDG_DOWNLOAD_DIR=\"/data/dl\"", "/data/dl"},
		{"spaces and escapes", "  XDG_DOWNLOAD_DIR = \"$HOME/My \\\"DL\\\" dir/\"\n", `/home/ann/My "DL" dir`},
		{"last wins", "XDG_DOWNLOAD_DIR=\"$HOME/a\"\nXDG_DOWNLOAD_DIR=\"$HOME/b\"\n", "/home/ann/b"},
		{"disabled ($HOME)", "XDG_DOWNLOAD_DIR=\"$HOME\"\n", ""},
		{"disabled ($HOME/)", "XDG_DOWNLOAD_DIR=\"$HOME/\"\n", ""},
		{"relative ignored", "XDG_DOWNLOAD_DIR=\"Downloads\"\n", ""},
		{"unquoted ignored", "XDG_DOWNLOAD_DIR=$HOME/Downloads\n", ""},
		{"other key", "XDG_DOWNLOAD_DIRS=\"$HOME/x\"\nXDG_MUSIC_DIR=\"$HOME/Music\"\n", ""},
		{"crlf", "XDG_DOWNLOAD_DIR=\"$HOME/Win\"\r\n", "/home/ann/Win"},
		{"empty", "", ""},
	}
	for _, tt := range tests {
		got := parseUserDirs([]byte(tt.content), home, "DOWNLOAD")
		if runtime.GOOS == "windows" && tt.want != "" {
			continue // the helper is used on Linux; path separators differ on Windows
		}
		if got != tt.want {
			t.Errorf("%s: parseUserDirs = %q, want %q", tt.name, got, tt.want)
		}
	}
}

func TestDesktopExecQuoting(t *testing.T) {
	tests := []struct {
		arg, exec, file string
	}{
		{"/usr/bin/chimeralink", "/usr/bin/chimeralink", "/usr/bin/chimeralink"},
		{"/opt/my app/chimeralink", `"/opt/my app/chimeralink"`, `"/opt/my app/chimeralink"`},
		{`/home/a\b/chimeralink`, `"/home/a\\b/chimeralink"`, `"/home/a\\\\b/chimeralink"`}, // four backslashes, per spec
		{"/home/$USER/chimeralink", `"/home/\$USER/chimeralink"`, `"/home/\\$USER/chimeralink"`},
		{"/srv/100%/chimeralink", "/srv/100%%/chimeralink", "/srv/100%%/chimeralink"},
		{"/a/`b`/\"c\"", "\"/a/\\`b\\`/\\\"c\\\"\"", "\"/a/\\\\`b\\\\`/\\\\\"c\\\\\"\""},
		{"", `""`, `""`},
	}
	for _, tt := range tests {
		exec := desktopExecArg(tt.arg)
		if exec != tt.exec {
			t.Errorf("desktopExecArg(%q) = %s, want %s", tt.arg, exec, tt.exec)
		}
		if file := desktopValue(exec); file != tt.file {
			t.Errorf("desktopValue(%s) = %s, want %s", exec, file, tt.file)
		}
		args, ok := parseDesktopExec(desktopValue(desktopExec([]string{tt.arg, "send"}, "%F")))
		if !ok || !slices.Equal(args, []string{tt.arg, "send", "%F"}) {
			t.Errorf("round trip of %q = %q (ok=%v)", tt.arg, args, ok)
		}
	}
	if _, ok := parseDesktopExec(`"unterminated`); ok {
		t.Error("unterminated quote accepted")
	}
	if got := desktopValue(" lead\ttab\nnl"); got != `\slead\ttab\nnl` {
		t.Errorf("desktopValue = %q", got)
	}
	if got := desktopUnescape(`\slead\ttab\nnl\\x\q`); got != " lead\ttab\nnl\\x\\q" {
		t.Errorf("desktopUnescape = %q", got)
	}
}

func TestDesktopEntries(t *testing.T) {
	exe := "/home/ann/My Apps/chimeralink"
	main := parseDesktopGroup(mainDesktopEntry(exe), "Desktop Entry")
	for k, want := range map[string]string{
		"Type": "Application", "Name": "ChimeraLink", "Icon": "chimeralink", "Terminal": "false",
		"Categories": "Network;FileTransfer;", "MimeType": "x-scheme-handler/chimeralink;",
		"Exec": `"/home/ann/My Apps/chimeralink" open-url %u`, "StartupWMClass": "ChimeraLink",
	} {
		if main[k] != want {
			t.Errorf("main %s = %q, want %q", k, main[k], want)
		}
	}
	send := parseDesktopGroup(sendDesktopEntry(exe), "Desktop Entry")
	if send["NoDisplay"] != "true" || send["MimeType"] != "application/octet-stream;inode/directory;" ||
		send["Exec"] != `"/home/ann/My Apps/chimeralink" send %F` {
		t.Errorf("send entry = %v", send)
	}
	auto := autostartEntry(exe)
	kv := parseDesktopGroup(auto, "Desktop Entry")
	if kv["Exec"] != `"/home/ann/My Apps/chimeralink" --background` || kv["X-GNOME-Autostart-enabled"] != "true" {
		t.Errorf("autostart entry = %v", kv)
	}
	dolphin := dolphinServiceMenu(exe)
	if a := parseDesktopGroup(dolphin, "Desktop Action SendWithChimeraLink"); a["Exec"] != `"/home/ann/My Apps/chimeralink" send %F` || a["Name"] != "Send with ChimeraLink" {
		t.Errorf("dolphin action = %v", a)
	}
	if d := parseDesktopGroup(dolphin, "Desktop Entry"); d["Type"] != "Service" || d["MimeType"] != "all/all;" || d["Actions"] != "SendWithChimeraLink;" {
		t.Errorf("dolphin entry = %v", d)
	}
}

func TestAutostartTargets(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "car epkg")
	if err := os.WriteFile(exe, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !autostartTargets(autostartEntry(exe), exe) {
		t.Fatal("autostart entry does not target exe")
	}
	if autostartTargets(autostartEntry("/other/chimeralink"), exe) {
		t.Fatal("foreign entry targets exe")
	}
	disabled := append(autostartEntry(exe), []byte("Hidden=true\n")...)
	if autostartTargets(disabled, exe) {
		t.Fatal("hidden entry counted as enabled")
	}
	gnomeOff := bytes.Replace(autostartEntry(exe), []byte("X-GNOME-Autostart-enabled=true"), []byte("X-GNOME-Autostart-enabled=false"), 1)
	if autostartTargets(gnomeOff, exe) {
		t.Fatal("GNOME-disabled entry counted as enabled")
	}
}

func TestShellQuote(t *testing.T) {
	if got := shellQuote(`/it's/a "dir"`); got != `'/it'\''s/a "dir"'` {
		t.Fatalf("shellQuote = %s", got)
	}
}

func TestParseNetProfiles(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want []netProfile
	}{
		{"array", `[{"Name":"Home","Category":"Private"},{"Name":"Cafe","Category":"Public"}]`,
			[]netProfile{{"Home", "Private"}, {"Cafe", "Public"}}},
		{"single", "\xef\xbb\xbf{\"Name\":\"Net\",\"Category\":\"Public\"}\r\n", []netProfile{{"Net", "Public"}}},
		{"numeric", `[{"Name":"Net 2","Category":0}]`, []netProfile{{"Net 2", "0"}}},
		{"null", "null", nil},
		{"empty", "  ", nil},
		{"empty array", "[]", []netProfile{}},
	}
	for _, tt := range tests {
		got, err := parseNetProfiles([]byte(tt.in))
		if err != nil {
			t.Errorf("%s: %v", tt.name, err)
			continue
		}
		if !slices.Equal(got, tt.want) {
			t.Errorf("%s: got %v, want %v", tt.name, got, tt.want)
		}
	}
	if _, err := parseNetProfiles([]byte("garbage")); err == nil {
		t.Error("garbage accepted")
	}
	warnings := publicNetworkWarnings([]netProfile{{"Cafe", "Public"}, {"Cafe", "Public"}, {"Home", "Private"}, {"", "0"}, {"Corp", "DomainAuthenticated"}})
	want := []string{
		`Your network "Cafe" is set to Public, so other devices can't see this PC. Set it to Private in Settings → Network & Internet.`,
		`Your network "Unidentified network" is set to Public, so other devices can't see this PC. Set it to Private in Settings → Network & Internet.`,
	}
	if !slices.Equal(warnings, want) {
		t.Errorf("warnings = %q", warnings)
	}
	if publicNetworkWarnings(nil) != nil {
		t.Error("warnings for no profiles")
	}
}

func TestFirstCommandToken(t *testing.T) {
	for in, want := range map[string]string{
		`"C:\Program Files\ChimeraLink\ChimeraLink.exe" --background`: `C:\Program Files\ChimeraLink\ChimeraLink.exe`,
		`C:\ChimeraLink\ChimeraLink.exe --background`:                 `C:\ChimeraLink\ChimeraLink.exe`,
		`  "C:\unterminated`: `C:\unterminated`,
		`C:\a.exe`:           `C:\a.exe`,
		``:                   ``,
	} {
		if got := firstCommandToken(in); got != want {
			t.Errorf("firstCommandToken(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCheckURL(t *testing.T) {
	good := []string{
		"http://127.0.0.1:47475/#token=abc&x=1", "https://example.com/a?b=c", "HTTPS://EXAMPLE.COM", "https://例え.jp/パス",
	}
	for _, u := range good {
		if _, err := checkURL(u, false); err != nil {
			t.Errorf("checkURL(%q) = %v", u, err)
		}
	}
	if _, err := checkURL("chimeralink://reveal/0123", true); err != nil {
		t.Errorf("chimeralink URL rejected: %v", err)
	}
	bad := []string{
		"", "chimeralink://open", "file:///etc/passwd", "javascript:alert(1)", "http://a b", "http://x/\"q", "http://x/\nq",
		"http:///nohost", "ms-settings:network", `https://x/\evil`, "-e", "http://x/\x7f",
	}
	for _, u := range bad {
		if _, err := checkURL(u, false); err == nil {
			t.Errorf("checkURL(%q) accepted", u)
		}
	}
}

func TestCheckPath(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "a file.txt")
	if err := os.WriteFile(f, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := checkPath(f + string(filepath.Separator)); err == nil && got != f {
		t.Errorf("checkPath cleaned to %q", got)
	}
	if _, err := checkPath(f); err != nil {
		t.Errorf("checkPath(%q) = %v", f, err)
	}
	for _, p := range []string{"", "relative/path", f + "\x00", f + "\nx", filepath.Join(dir, "missing")} {
		if _, err := checkPath(p); err == nil {
			t.Errorf("checkPath(%q) accepted", p)
		}
	}
}

func TestAppBundleOf(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("macOS paths")
	}
	for exe, want := range map[string]string{
		"/Applications/ChimeraLink.app/Contents/MacOS/chimeralink-core": "/Applications/ChimeraLink.app",
		"/Users/Morgan/Dev/My App.APP/Contents/MacOS/x":                 "/Users/Morgan/Dev/My App.APP",
		"/usr/local/bin/chimeralink":                                    "",
		"/x/.app/Contents/MacOS/y":                                      "",
		"/x/A.app/Contents/Resources/y":                                 "",
		"":                                                              "",
	} {
		if got := appBundleOf(exe); got != want {
			t.Errorf("appBundleOf(%q) = %q, want %q", exe, got, want)
		}
	}
}

func TestNormalizeResult(t *testing.T) {
	r := normalizeResult(InstallResult{})
	if r.Installed == nil || r.Notes == nil {
		t.Fatal("nil slices")
	}
}

func TestCappedBuffer(t *testing.T) {
	b := &cappedBuffer{max: 5}
	for _, s := range []string{"abc", "defg", "h"} {
		if n, err := b.Write([]byte(s)); n != len(s) || err != nil {
			t.Fatalf("Write = %d, %v", n, err)
		}
	}
	if b.String() != "abcde" || !b.overflow {
		t.Fatalf("buffer = %q overflow=%v", b.String(), b.overflow)
	}
}

func TestLastLine(t *testing.T) {
	if got := lastLine("first\nsecond error\n\n", 100); got != "second error" {
		t.Fatalf("lastLine = %q", got)
	}
	if got := lastLine(strings.Repeat("é", 10), 5); got != "éé…" {
		t.Fatalf("lastLine(truncated) = %q", got)
	}
}

func TestWriteAndCopyFileAtomic(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "sub", "f.txt")
	if err := writeFileIn(p, []byte("one"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(p, []byte("two"), 0o600); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(p); string(data) != "two" {
		t.Fatalf("content = %q", data)
	}
	dst := filepath.Join(dir, "copy")
	if err := copyFileAtomic(p, dst, 0o755); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(dst); string(data) != "two" {
		t.Fatalf("copy = %q", data)
	}
	if runtime.GOOS != "windows" {
		if fi, _ := os.Stat(dst); fi.Mode().Perm() != 0o755 {
			t.Fatalf("mode = %v", fi.Mode())
		}
	}
	if err := copyFileAtomic(dir, filepath.Join(dir, "x"), 0o644); err == nil {
		t.Fatal("copied a directory")
	}
	entries, _ := os.ReadDir(filepath.Join(dir, "sub"))
	if len(entries) != 1 {
		t.Fatalf("temporary files left behind: %v", entries)
	}
	if err := removeIfExists(filepath.Join(dir, "missing")); err != nil {
		t.Fatal(err)
	}
}

func TestIconPNG(t *testing.T) {
	a := IconPNG()
	if len(a) < 8 || !bytes.Equal(a[:8], []byte("\x89PNG\r\n\x1a\n")) {
		t.Fatalf("IconPNG is not a PNG (%d bytes)", len(a))
	}
	a[0] = 0
	if IconPNG()[0] != 0x89 {
		t.Fatal("IconPNG returned shared storage")
	}
}

func TestOSMatchesRuntime(t *testing.T) {
	want := map[string]protocol.Platform{"darwin": protocol.PlatformMac, "windows": protocol.PlatformWindows, "linux": protocol.PlatformLinux}[runtime.GOOS]
	if want == "" {
		want = protocol.PlatformOther
	}
	if got := OS(); got != want {
		t.Fatalf("OS() = %q, want %q", got, want)
	}
}

func TestConfigDirHonoursChimeraLinkHome(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CHIMERALINK_HOME", dir)
	if got, err := ConfigDir(); err != nil || got != dir {
		t.Fatalf("ConfigDir = %q, %v; want %q", got, err, dir)
	}
	t.Chdir(dir)
	t.Setenv("CHIMERALINK_HOME", "rel")
	got, err := ConfigDir()
	if err != nil || !filepath.IsAbs(got) || filepath.Base(got) != "rel" {
		t.Fatalf("relative CHIMERALINK_HOME → %q, %v", got, err)
	}
}

func TestPickerBusy(t *testing.T) {
	if !pickerMu.TryLock() {
		t.Fatal("picker lock held")
	}
	defer pickerMu.Unlock()
	if _, err := PickFiles(); !errors.Is(err, errPickerBusy) {
		t.Fatalf("PickFiles while busy = %v", err)
	}
	if _, err := PickFolders(); !errors.Is(err, errPickerBusy) {
		t.Fatalf("PickFolders while busy = %v", err)
	}
	if _, err := PickDirectory("x"); !errors.Is(err, errPickerBusy) {
		t.Fatalf("PickDirectory while busy = %v", err)
	}
}

func TestInvalidInputsNeverLaunch(t *testing.T) {
	// Validation fails before any helper process is started.
	if err := OpenURL("file:///etc/passwd"); err == nil {
		t.Error("OpenURL accepted file://")
	}
	if err := OpenAppWindow("chimeralink://open"); err == nil {
		t.Error("OpenAppWindow accepted chimeralink://")
	}
	if err := Reveal("relative.txt"); err == nil {
		t.Error("Reveal accepted a relative path")
	}
	if err := OpenPath(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Error("OpenPath accepted a missing file")
	}
	if err := StartDetached("", nil); err == nil {
		t.Error("StartDetached accepted an empty path")
	}
}

func TestRecoverHelpers(t *testing.T) {
	f := func() (err error) {
		defer recoverErr(&err)
		panic("boom")
	}
	if err := f(); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("recoverErr = %v", err)
	}
	g := func() (s string) {
		defer recoverValue(&s, "fallback")
		panic("boom")
	}
	if got := g(); got != "fallback" {
		t.Fatalf("recoverValue = %q", got)
	}
	h := func() {
		defer recoverQuiet()
		panic("boom")
	}
	h()
}
