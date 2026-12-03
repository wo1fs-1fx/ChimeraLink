//go:build unix

package main

import "syscall"

// terminateProcess asks process pid to quit (SIGTERM).
func terminateProcess(pid int) error { return syscall.Kill(pid, syscall.SIGTERM) }
