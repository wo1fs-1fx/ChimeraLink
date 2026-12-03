//go:build windows

package platform

import (
	"os"
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

// hideConsole makes a console helper (PowerShell, cmd) start without a visible window.
func hideConsole(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.HideWindow = true
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_NO_WINDOW
}

// noConsoleWindow starts a console helper without a console window but, unlike
// hideConsole, without STARTF_USESHOWWINDOW/SW_HIDE: Windows applies that show state to
// the first window the process shows, which would hide a helper's file dialog.
func noConsoleWindow(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_NO_WINDOW
}

// rootDir is the working directory of long-lived children when the home directory is
// unknown (see detachedDir): the root of the system drive, or "" (this process's) when
// %SystemDrive% is not a drive letter.
func rootDir() string {
	if d := os.Getenv("SystemDrive"); len(d) == 2 && d[1] == ':' {
		return d + `\`
	}
	return ""
}

// detach makes cmd independent of this process: no console (so no console window
// flashes up) and its own process group (Ctrl+C in a parent console does not reach it).
func detach(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= windows.DETACHED_PROCESS | windows.CREATE_NEW_PROCESS_GROUP
}

// interruptOnCancel keeps the default cancellation (TerminateProcess): console
// helpers cannot be sent an interrupt on Windows.
func interruptOnCancel(*exec.Cmd) {}
