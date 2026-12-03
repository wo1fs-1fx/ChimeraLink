//go:build !linux && !darwin

package app

import (
	"errors"
	"net"
)

// closeOnExec: passed descriptors exist only where systemd does.
func closeOnExec(int) {}

// uiListenerFromFD: socket activation is a systemd (Linux) feature.
func uiListenerFromFD(int) (net.Listener, error) {
	return nil, errors.ErrUnsupported
}

// isListening: no passed listeners on this OS.
func isListening(*net.TCPListener) bool { return false }
