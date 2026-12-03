//go:build windows

package platform

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// These tests only run on Windows. They never show windows, dialogs or toasts and
// never write to the registry.

func TestWindowsPaths(t *testing.T) {
	t.Setenv("CHIMERALINK_HOME", "")
	dir, err := ConfigDir()
	if err != nil || !filepath.IsAbs(dir) || !strings.EqualFold(filepath.Base(dir), "ChimeraLink") {
		t.Errorf("ConfigDir = %q, %v", dir, err)
	}
	if loc := InstallLocation(); !strings.HasSuffix(strings.ToLower(loc), strings.ToLower(`\Programs\ChimeraLink\ChimeraLink.exe`)) {
		t.Errorf("InstallLocation = %q", loc)
	}
	if d := DefaultDownloadDir(); !filepath.IsAbs(d) {
		t.Errorf("DefaultDownloadDir = %q", d)
	}
	if p := sendToShortcutPath(); !strings.HasSuffix(p, `\ChimeraLink.lnk`) {
		t.Errorf("sendToShortcutPath = %q", p)
	}
	if p := startMenuShortcutPath(); !strings.HasSuffix(p, `\ChimeraLink.lnk`) {
		t.Errorf("startMenuShortcutPath = %q", p)
	}
	if exe := powerShellExe(); !strings.EqualFold(filepath.Base(exe), "powershell.exe") {
		t.Errorf("powerShellExe = %q", exe)
	}
}

func TestWindowsDeviceInfo(t *testing.T) {
	if DeviceName() == "" {
		t.Error("empty device name")
	}
	switch k := DeviceKind(); k {
	case "laptop", "desktop", "unknown":
	default:
		t.Errorf("DeviceKind = %q", k)
	}
	_ = browserCandidates()
	_ = toastAppID()
	_ = LaunchAtLogin()
	_ = NetworkWarnings()
}

func TestPowerShellRoundTrip(t *testing.T) {
	const script = `$ms = New-Object System.IO.MemoryStream
[Console]::OpenStandardInput().CopyTo($ms)
Write-Utf8 ([System.Text.Encoding]::UTF8.GetString($ms.ToArray()) + '|' + [string]$env:CHIMERALINK_X)
`
	in := "héllo ✓ 😀\r\nline 2\n"
	out, err := runPowerShell(script, psOpts{stdin: []byte(in), env: []string{"CHIMERALINK_X=ünï \"q\" & <x>"}})
	if err != nil {
		t.Fatal(err)
	}
	if want := in + "|ünï \"q\" & <x>"; string(out) != want {
		t.Fatalf("round trip = %q, want %q", out, want)
	}
}

func TestPowerShellErrors(t *testing.T) {
	_, err := runPowerShell(`throw 'boom from script'`, psOpts{})
	if exitCodeOf(err) != 1 || !strings.Contains(stderrOf(err), "boom from script") {
		t.Fatalf("err = %v (stderr %q)", err, stderrOf(err))
	}
}

// TestPowerShellScriptsParse checks every shipped script with PowerShell's own parser.
func TestPowerShellScriptsParse(t *testing.T) {
	const check = `$errs = $null
$tokens = $null
$null = [System.Management.Automation.Language.Parser]::ParseInput([string]$env:CHIMERALINK_SCRIPT, [ref]$tokens, [ref]$errs)
foreach ($e in $errs) { Write-Utf8 ($e.Message + [char]10) }
`
	for name, script := range psScripts() {
		out, err := runPowerShell(check, psOpts{env: []string{"CHIMERALINK_SCRIPT=" + script}})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(out) > 0 {
			t.Errorf("%s: syntax errors:\n%s", name, out)
		}
	}
}

func TestWindowsStdHandles(t *testing.T) {
	// Without a parent console AttachConsole is a no-op; with one it keeps usable
	// handles. Either way the standard files must stay non-nil.
	AttachConsole()
	if os.Stdout == nil || os.Stderr == nil || os.Stdin == nil {
		t.Fatal("standard files became nil")
	}
}
