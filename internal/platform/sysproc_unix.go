//go:build unix

package platform

import (
	"os/exec"
	"syscall"
)

// hideConsole is a no-op on unix (helpers never open windows of their own).
func hideConsole(*exec.Cmd) {}

// noConsoleWindow is a no-op on unix.
func noConsoleWindow(*exec.Cmd) {}

// interruptOnCancel makes a cancelled cmd (created with exec.CommandContext) receive
// SIGINT instead of SIGKILL; exec kills it if it is still running cmd.WaitDelay later.
func interruptOnCancel(cmd *exec.Cmd) {
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGINT) }
}

// rootDir is the working directory of long-lived children when the home directory is
// unknown (see detachedDir).
func rootDir() string { return "/" }

// detach starts cmd in a new session so it survives this process and does not receive
// signals aimed at our terminal or process group.
func detach(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setsid = true
}
