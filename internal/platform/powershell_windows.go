//go:build windows

package platform

import (
	"path/filepath"
	"time"

	"golang.org/x/sys/windows"
)

// Runner for the PowerShell scripts in psscripts.go: every script runs in a hidden
// Windows PowerShell 5.1 started with -EncodedCommand.

// psOpts configures runPowerShell.
type psOpts struct {
	env     []string // extra KEY=VALUE environment entries
	stdin   []byte   // data for the script's stdin
	sta     bool     // run in a single-threaded apartment (WinForms dialogs, clipboard)
	dialog  bool     // the script shows a window (file dialogs)
	timeout time.Duration
	maxOut  int
}

// powerShellExe returns the absolute path of Windows PowerShell 5.1.
func powerShellExe() string {
	if dir, err := windows.GetSystemDirectory(); err == nil && dir != "" {
		p := filepath.Join(dir, "WindowsPowerShell", "v1.0", "powershell.exe")
		if fileExists(p) {
			return p
		}
	}
	return "powershell.exe"
}

// runPowerShell runs script in a hidden Windows PowerShell and returns its stdout.
func runPowerShell(script string, o psOpts) ([]byte, error) {
	return run(powerShellExe(), powerShellArgs(script, o.sta), runOpts{
		timeout: o.timeout,
		env:     o.env,
		stdin:   o.stdin,
		maxOut:  o.maxOut,
		console: true,
		dialog:  o.dialog,
	})
}
