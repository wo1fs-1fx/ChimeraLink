//go:build !darwin

package transfer

import (
	"os"
	"time"
)

// quarantineSupported reports whether received items are marked on this system:
// only macOS has a quarantine attribute.
const quarantineSupported = false

func quarantineValue(time.Time) string { return "" }

func quarantine(string, string) error { return nil }

func quarantineFile(*os.File, string) error { return nil }
