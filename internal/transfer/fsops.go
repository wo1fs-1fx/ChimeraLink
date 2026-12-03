package transfer

import (
	"errors"
	"io/fs"
	"os"
)

// renameCheckFirst is the portable fallback of renameNoReplace for filesystems
// without an atomic no-replace rename: it refuses an existing destination and
// otherwise renames (a tiny race remains; the placement mutex covers ChimeraLink itself).
func renameCheckFirst(src, dst string) error {
	if _, err := os.Lstat(dst); err == nil {
		return &os.LinkError{Op: "rename", Old: src, New: dst, Err: fs.ErrExist}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return os.Rename(src, dst)
}
