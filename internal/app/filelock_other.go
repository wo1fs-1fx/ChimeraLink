//go:build !(darwin || linux || freebsd || netbsd || openbsd || dragonfly || windows)

package app

import "os"

// Other systems have no file locking here: every lock succeeds (the behaviour
// before the core lock existed).
func lockFile(*os.File) error { return nil }

func unlockFile(*os.File) {}
