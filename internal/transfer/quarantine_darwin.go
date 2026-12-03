//go:build darwin

package transfer

import (
	"fmt"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// quarantineSupported reports whether received items are marked on this system.
const quarantineSupported = true

// quarantineAttr is the extended attribute that makes macOS (Gatekeeper) check an
// item that came from another computer before it is opened, as it does for AirDrop
// and browser downloads.
const quarantineAttr = "com.apple.quarantine"

// receivedAttr is ChimeraLink's own mark on every item it received from another
// device, set next to quarantineAttr with the same value. cp, ditto and Finder keep it
// as it is on copies, while they write a copy's quarantineAttr without its agent
// ("0281;<time>;;"), so scripts/install-macos.sh can still tell a copy of a received
// file. Nothing else reads it.
const receivedAttr = "engineering.chimera.link.received"

// markAttrs are the attributes that mark a received item, in the order they are set.
var markAttrs = [...]string{quarantineAttr, receivedAttr}

// quarantineValue is the value of both attributes for items received at t:
// "<flags>;<unix seconds, hex>;<agent>;" (no event ID).
func quarantineValue(t time.Time) string {
	return fmt.Sprintf("0081;%08x;ChimeraLink;", t.Unix())
}

// quarantine sets markAttrs on p itself (never through a symlink). It sets each one it
// can and returns the first failure.
func quarantine(p, value string) error {
	var first error
	for _, name := range markAttrs {
		if err := unix.Lsetxattr(p, name, []byte(value), 0); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// quarantineFile sets markAttrs on the open file f (fsetxattr: no path lookup, so it is
// the file that was just created exclusively). It sets each one it can and returns the
// first failure.
func quarantineFile(f *os.File, value string) error {
	rc, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var first error
	if err := rc.Control(func(fd uintptr) {
		for _, name := range markAttrs {
			if err := unix.Fsetxattr(int(fd), name, []byte(value), 0); err != nil && first == nil {
				first = err
			}
		}
	}); err != nil {
		return err
	}
	return first
}
