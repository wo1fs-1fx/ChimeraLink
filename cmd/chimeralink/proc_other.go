//go:build !unix

package main

import "chimeralink/internal/platform"

// terminateProcess is only needed for the Linux desktop companion.
func terminateProcess(int) error { return platform.ErrUnsupported }
