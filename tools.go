//go:build tools

// Package tools pins third-party dependencies that are imported only from
// build-tagged files, so `go mod tidy` keeps them for every platform.
package tools

import (
	_ "fyne.io/systray"
	_ "golang.org/x/net/ipv4"
	_ "golang.org/x/sys/unix"
	_ "golang.org/x/sys/windows"
	_ "golang.org/x/sys/windows/registry"
	_ "golang.org/x/text/unicode/norm"
)
