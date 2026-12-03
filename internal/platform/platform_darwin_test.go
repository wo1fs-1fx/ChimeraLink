//go:build darwin

package platform

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"chimeralink/internal/protocol"
	"chimeralink/internal/version"
)

func TestDarwinDeviceName(t *testing.T) {
	name := DeviceName()
	if name == "" || strings.ContainsAny(name, "\n\r\t") {
		t.Fatalf("DeviceName = %q", name)
	}
	out, err := exec.Command(toolScutil, "--get", "ComputerName").Output()
	if err == nil && strings.TrimSpace(string(out)) != "" {
		if want := cleanDeviceName(strings.TrimSpace(string(out))); name != want {
			t.Fatalf("DeviceName = %q, want %q", name, want)
		}
	}
}

func TestDarwinDeviceKind(t *testing.T) {
	kind := DeviceKind()
	if kind != "laptop" && kind != "desktop" {
		t.Fatalf("DeviceKind = %q", kind)
	}
	out, _ := exec.Command(toolPmset, "-g", "batt").Output()
	if bytes.Contains(out, []byte("InternalBattery")) && kind != "laptop" {
		t.Fatalf("machine with an internal battery reported as %q", kind)
	}
}

func TestDarwinDirectories(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if got, want := DefaultDownloadDir(), filepath.Join(home, "Downloads"); got != want {
		t.Errorf("DefaultDownloadDir = %q, want %q", got, want)
	}
	t.Setenv("CHIMERALINK_HOME", "")
	if got, err := ConfigDir(); err != nil || got != filepath.Join(home, "Library", "Application Support", "ChimeraLink") {
		t.Errorf("ConfigDir = %q, %v", got, err)
	}
	tmp := t.TempDir()
	t.Setenv("CHIMERALINK_HOME", tmp)
	if got, err := ConfigDir(); err != nil || got != tmp {
		t.Errorf("ConfigDir with CHIMERALINK_HOME = %q, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(tmp, "Library")); !errors.Is(err, os.ErrNotExist) {
		t.Error("ConfigDir created directories")
	}
}

func TestDarwinExecutablePath(t *testing.T) {
	exe, err := ExecutablePath()
	if err != nil || !filepath.IsAbs(exe) {
		t.Fatalf("ExecutablePath = %q, %v", exe, err)
	}
	if !fileExists(exe) {
		t.Fatalf("%s does not exist", exe)
	}
	if resolved, _ := filepath.EvalSymlinks(exe); resolved != exe {
		t.Fatalf("symlinks not resolved: %q vs %q", exe, resolved)
	}
	if b := AppBundlePath(); b != "" {
		t.Fatalf("test binary reported inside bundle %q", b)
	}
}

func TestDarwinNotApplicable(t *testing.T) {
	if InstallLocation() != "" || !IsInstalled() {
		t.Error("macOS install location should be empty and IsInstalled true")
	}
	if _, err := SelfInstall(); !errors.Is(err, ErrUnsupported) {
		t.Errorf("SelfInstall = %v", err)
	}
	if err := Uninstall(); !errors.Is(err, ErrUnsupported) {
		t.Errorf("Uninstall = %v", err)
	}
	if err := RepairFirewall(); !errors.Is(err, ErrUnsupported) {
		t.Errorf("RepairFirewall = %v", err)
	}
	if err := RegisterURLScheme(); err != nil {
		t.Errorf("RegisterURLScheme = %v", err)
	}
	AttachConsole()
	if OS() != protocol.PlatformMac {
		t.Errorf("OS = %q", OS())
	}
}

// onlyPlainText reports whether `clipboard info` describes an empty clipboard or one
// holding nothing but plain text (so saving/restoring it as text loses nothing).
func onlyPlainText(info string) bool {
	info = strings.TrimSpace(info)
	if info == "" {
		return true
	}
	parts := strings.Split(info, ", ")
	for i := 0; i < len(parts); i += 2 {
		switch strings.TrimSpace(parts[i]) {
		case "«class utf8»", "«class ut16»", "string", "Unicode text":
		default:
			return false
		}
	}
	return true
}

func TestDarwinClipboardRoundTrip(t *testing.T) {
	// It briefly replaces the user's clipboard (and restores plain text), so it only
	// runs when asked for.
	if os.Getenv("CHIMERALINK_DESKTOP_TESTS") != "1" {
		t.Skip("set CHIMERALINK_DESKTOP_TESTS=1 to test the real clipboard")
	}
	info, err := run(toolOsascript, []string{"-e", "clipboard info"}, runOpts{timeout: quickTimeout, env: utf8Env})
	if err != nil {
		t.Skipf("cannot inspect the clipboard: %v", err)
	}
	if !onlyPlainText(string(info)) {
		t.Skip("the clipboard holds non-text data; leaving it untouched")
	}
	saved, err := ReadClipboard()
	if err != nil {
		t.Fatalf("ReadClipboard: %v", err)
	}
	t.Cleanup(func() {
		if err := CopyToClipboard(saved); err != nil {
			t.Errorf("restore clipboard: %v", err)
		}
	})
	for _, want := range []string{"ChimeraLink ✓ test — 日本語 😀\nline 2\ttab\n", ""} {
		if err := CopyToClipboard(want); err != nil {
			t.Fatalf("CopyToClipboard: %v", err)
		}
		got, err := ReadClipboard()
		if err != nil || got != want {
			t.Fatalf("ReadClipboard = %q, %v; want %q", got, err, want)
		}
	}
}

func TestDarwinNetworkWarnings(t *testing.T) {
	for _, w := range NetworkWarnings() {
		if w != firewallBlockAllWarning {
			t.Errorf("unexpected warning %q", w)
		}
	}
}

func TestFirewallBlocksAll(t *testing.T) {
	never := func() string { t.Error("--getblockall queried needlessly"); return "" }
	tests := []struct {
		state, blockAll string
		want            bool
	}{
		{"Firewall is disabled. (State = 0)", "", false},
		{"Firewall is enabled. (State = 1)", "Firewall has block all state set to disabled.", false},
		{"Firewall is enabled. (State = 1)", "Firewall has block all state set to enabled.", true},
		{"Firewall is enabled. (State = 1)", "Block all ENABLED!", true},
		{"Firewall is blocking all non-essential incoming connections. (State = 2)", "", true},
		{"Firewall is enabled. (State = 1)", "", false},
	}
	for _, tt := range tests {
		fn := func() string { return tt.blockAll }
		if strings.Contains(tt.state, "State = 0") || strings.Contains(tt.state, "State = 2") {
			fn = never
		}
		if got := firewallBlocksAll(tt.state, fn); got != tt.want {
			t.Errorf("firewallBlocksAll(%q, %q) = %v", tt.state, tt.blockAll, got)
		}
	}
}

func TestDarwinKeepAwake(t *testing.T) {
	t.Cleanup(func() { KeepAwake(false) })
	KeepAwake(true)
	if !awake.running() {
		t.Fatal("caffeinate not running")
	}
	pid := awake.pid()
	KeepAwake(true)
	if awake.pid() != pid {
		t.Fatal("KeepAwake(true) is not idempotent")
	}
	KeepAwake(false)
	if awake.running() || awake.pid() != 0 {
		t.Fatal("caffeinate still running")
	}
	KeepAwake(false)
	// A helper that died on its own is replaced on the next KeepAwake(true).
	KeepAwake(true)
	if p, err := os.FindProcess(awake.pid()); err == nil {
		_ = p.Kill()
	}
	deadline := time.Now().Add(3 * time.Second)
	for awake.running() && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	KeepAwake(true)
	if !awake.running() {
		t.Fatal("dead helper was not replaced")
	}
}

func plutilLint(t *testing.T, path string) {
	t.Helper()
	if out, err := exec.Command("/usr/bin/plutil", "-lint", path).CombinedOutput(); err != nil {
		t.Fatalf("plutil -lint %s: %v\n%s", path, err, out)
	}
}

func plutilExtract(t *testing.T, path, keyPath string) string {
	t.Helper()
	out, err := exec.Command("/usr/bin/plutil", "-extract", keyPath, "raw", "-o", "-", path).Output()
	if err != nil {
		t.Fatalf("plutil -extract %s %s: %v", keyPath, path, err)
	}
	return strings.TrimSuffix(string(out), "\n")
}

func TestLaunchAgentPlist(t *testing.T) {
	dir := t.TempDir()
	exe := `/Applications/Tom & Jerry's <"Apps">/ChimeraLink.app/Contents/MacOS/chimeralink-core ✓`
	p := filepath.Join(dir, "agent.plist")
	if err := os.WriteFile(p, launchAgentPlist(exe), 0o644); err != nil {
		t.Fatal(err)
	}
	plutilLint(t, p)
	if got := plutilExtract(t, p, "ProgramArguments.0"); got != exe {
		t.Errorf("ProgramArguments.0 = %q", got)
	}
	if got := plutilExtract(t, p, "ProgramArguments.1"); got != "--background" {
		t.Errorf("ProgramArguments.1 = %q", got)
	}
	if got := plutilExtract(t, p, "Label"); got != version.BundleID {
		t.Errorf("Label = %q", got)
	}
	if got := plutilExtract(t, p, "RunAtLoad"); got != "true" {
		t.Errorf("RunAtLoad = %q", got)
	}
	if got := plistProgram(launchAgentPlist(exe)); got != exe {
		t.Errorf("plistProgram = %q", got)
	}
	if got := plistProgram([]byte(plistHeader + "<dict><key>Program</key><string>/bin/x</string></dict></plist>")); got != "/bin/x" {
		t.Errorf("plistProgram(Program) = %q", got)
	}
	if got := plistProgram([]byte("not xml <")); got != "" {
		t.Errorf("plistProgram(garbage) = %q", got)
	}
}

func TestDarwinLaunchAtLoginInTempHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if LaunchAtLogin() {
		t.Fatal("enabled before registration")
	}
	if err := SetLaunchAtLogin(true); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(home, "Library", "LaunchAgents", version.BundleID+".plist")
	plutilLint(t, p)
	if !LaunchAtLogin() {
		t.Fatal("LaunchAtLogin false after enabling")
	}
	exe, _ := ExecutablePath()
	if got := plutilExtract(t, p, "ProgramArguments.0"); got != exe {
		t.Fatalf("agent runs %q, want %q", got, exe)
	}
	// A login item for another executable does not count.
	if err := os.WriteFile(p, launchAgentPlist("/Applications/Other.app/Contents/MacOS/other"), 0o644); err != nil {
		t.Fatal(err)
	}
	if LaunchAtLogin() {
		t.Fatal("foreign login item counted")
	}
	if err := SetLaunchAtLogin(false); err != nil {
		t.Fatal(err)
	}
	if LaunchAtLogin() || fileExists(p) {
		t.Fatal("login item still present")
	}
	if err := SetLaunchAtLogin(false); err != nil {
		t.Fatalf("disabling twice: %v", err)
	}
}

func TestQuickActionFiles(t *testing.T) {
	home := t.TempDir()
	dir, err := writeQuickAction(home)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(home, "Library", "Services", "Send with ChimeraLink.workflow"); dir != want {
		t.Fatalf("workflow at %q, want %q", dir, want)
	}
	info := filepath.Join(dir, "Contents", "Info.plist")
	doc := filepath.Join(dir, "Contents", "document.wflow")
	plutilLint(t, info)
	plutilLint(t, doc)
	for key, want := range map[string]string{
		"NSServices.0.NSMenuItem.default":                        "Send with ChimeraLink",
		"NSServices.0.NSMessage":                                 "runWorkflowAsService",
		"NSServices.0.NSRequiredContext.NSApplicationIdentifier": "com.apple.finder",
		"NSServices.0.NSSendFileTypes.0":                         "public.item",
	} {
		if got := plutilExtract(t, info, key); got != want {
			t.Errorf("Info.plist %s = %q, want %q", key, got, want)
		}
	}
	for key, want := range map[string]string{
		"actions.0.action.ActionParameters.COMMAND_STRING": `open -b engineering.chimera.link "$@"`,
		"actions.0.action.ActionParameters.inputMethod":    "1",
		"actions.0.action.ActionParameters.shell":          "/bin/zsh",
		"actions.0.action.ActionBundlePath":                "/System/Library/Automator/Run Shell Script.action",
		"actions.0.action.BundleIdentifier":                "com.apple.RunShellScript",
		"workflowMetaData.serviceInputTypeIdentifier":      "com.apple.Automator.fileSystemObject",
		"workflowMetaData.serviceOutputTypeIdentifier":     "com.apple.Automator.nothing",
		"workflowMetaData.workflowTypeIdentifier":          "com.apple.Automator.servicesMenu",
		"workflowMetaData.serviceApplicationBundleID":      "com.apple.finder",
	} {
		if got := plutilExtract(t, doc, key); got != want {
			t.Errorf("document.wflow %s = %q, want %q", key, got, want)
		}
	}
	// Rewriting is idempotent and leaves no temporary files.
	if _, err := writeQuickAction(home); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(filepath.Join(dir, "Contents"))
	if len(entries) != 2 {
		t.Fatalf("unexpected files: %v", entries)
	}
	// The command is XML-escaped correctly for arbitrary input.
	odd := filepath.Join(t.TempDir(), "odd.wflow")
	cmd := `echo "<&>" 'x' $1`
	if err := os.WriteFile(odd, quickActionDocument(cmd), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := plutilExtract(t, odd, "actions.0.action.ActionParameters.COMMAND_STRING"); got != cmd {
		t.Errorf("COMMAND_STRING = %q", got)
	}
}

func TestAppleScriptsCompile(t *testing.T) {
	dir := t.TempDir()
	for name, script := range map[string]string{
		"notify": asNotify, "files": asPickFiles, "folders": asPickFolders, "directory": asPickDirectory,
	} {
		// osacompile only compiles: no dialog or notification is shown.
		out := filepath.Join(dir, name+".scpt")
		if b, err := exec.Command("/usr/bin/osacompile", "-o", out, "-e", script).CombinedOutput(); err != nil {
			t.Errorf("%s does not compile: %v\n%s", name, err, b)
		}
	}
}

func TestAppleScriptPathHelpers(t *testing.T) {
	dir := t.TempDir()
	names := []string{"plain.txt", "with space é ✓.txt", `back\slash`, "new\nline", "carriage\rreturn", `quote"s`, "folder"}
	var want []string
	for _, n := range names {
		p := filepath.Join(dir, n)
		var err error
		if n == "folder" {
			err = os.Mkdir(p, 0o755)
		} else {
			err = os.WriteFile(p, nil, 0o644)
		}
		if err != nil {
			t.Fatal(err)
		}
		real, _ := filepath.EvalSymlinks(p) // aliases resolve /var → /private/var
		want = append(want, real)
	}
	// Same handlers as the pickers, fed with aliases instead of a dialog's result.
	script := `on run argv
	set theList to {}
	repeat with p in argv
		set end of theList to (POSIX file (p as text)) as alias
	end repeat
	return my joinPaths(theList)
end run
` + asPathHelpers
	out, err := osascriptRun(script, runOpts{timeout: actionTimeout}, want...)
	if err != nil {
		t.Fatal(err)
	}
	if got := parsePickerOutput(out); !slices.Equal(got, want) {
		t.Fatalf("parsePickerOutput = %q, want %q", got, want)
	}
}

func TestDarwinPickerCancel(t *testing.T) {
	// error -128 is what `choose file` raises when the user presses Cancel.
	paths, err := runPicker("on run argv\n\terror number -128\nend run", "x")
	if err != nil || paths != nil {
		t.Fatalf("cancel = %q, %v", paths, err)
	}
	if _, err := runPicker("on run argv\n\terror \"boom\" number 42\nend run", "x"); err == nil {
		t.Fatal("script error not reported")
	}
}

func TestOsascriptArgsCannotBecomeOptions(t *testing.T) {
	// Were "-e" parsed as an option, the second argument would become (harmless)
	// script source and osascript would fail instead of echoing it back.
	out, err := osascriptRun("on run argv\n\treturn (item 1 of argv) & \"|\" & (item 2 of argv)\nend run", runOpts{}, "-e", `return "pwned"`)
	if err != nil || strings.TrimSpace(string(out)) != `-e|return "pwned"` {
		t.Fatalf("osascript argv = %q, %v", out, err)
	}
}
