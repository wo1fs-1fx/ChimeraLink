//go:build !unix && !windows

package platform

import "os/exec"

// hideConsole is a no-op on this OS.
func hideConsole(*exec.Cmd) {}

// noConsoleWindow is a no-op on this OS.
func noConsoleWindow(*exec.Cmd) {}

// rootDir is the working directory of long-lived children when the home directory is
// unknown (see detachedDir).
func rootDir() string { return "/" }

// detach is a no-op on this OS.
func detach(*exec.Cmd) {}

// interruptOnCancel keeps the default cancellation (kill) on this OS.
func interruptOnCancel(*exec.Cmd) {}
