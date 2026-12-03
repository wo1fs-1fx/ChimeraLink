//go:build darwin

package transfer

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// renameNoReplace renames src to dst, failing with an error matching fs.ErrExist if
// dst exists.
func renameNoReplace(src, dst string) error {
	err := unix.RenamexNp(src, dst, unix.RENAME_EXCL)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, unix.ENOTSUP), errors.Is(err, unix.EINVAL), errors.Is(err, unix.ENOSYS):
		return renameCheckFirst(src, dst) // filesystem without RENAME_EXCL
	}
	return &os.LinkError{Op: "rename", Old: src, New: dst, Err: err}
}
