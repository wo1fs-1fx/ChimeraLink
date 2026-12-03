//go:build !linux

package platform

import "net"

// loopbackPeerUID: socket owners are only looked up on Linux.
func loopbackPeerUID(local, remote net.Addr) (int, bool) { return 0, false }
