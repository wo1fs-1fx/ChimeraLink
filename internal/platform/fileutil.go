package platform

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// writeFileAtomic writes data to path via a temporary file in the same directory and a
// rename, so readers never see a partial file. The parent directory must exist.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	return replaceFile(path, perm, func(w io.Writer) error {
		_, err := w.Write(data)
		return err
	})
}

// copyFileAtomic copies the regular file src to dst (temporary file + rename) with mode
// perm. The parent directory of dst must exist.
func copyFileAtomic(src, dst string, perm os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	fi, err := in.Stat()
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", src)
	}
	return replaceFile(dst, perm, func(w io.Writer) error {
		n, err := io.Copy(w, in)
		if err == nil && n != fi.Size() {
			err = fmt.Errorf("copied %d of %d bytes from %s", n, fi.Size(), src)
		}
		return err
	})
}

// replaceFile creates a temporary sibling of path, lets fill write it, syncs it, sets
// perm and renames it over path. The temporary file is removed on any failure; the
// returned errors keep their cause (errors.Is works on them).
func replaceFile(path string, perm os.FileMode, fill func(io.Writer) error) (err error) {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() {
		if err != nil {
			_ = f.Close()
			_ = os.Remove(tmp)
		}
	}()
	if err = fill(f); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Chmod(tmp, perm); err != nil {
		return err
	}
	if err = os.Rename(tmp, path); err != nil {
		return err
	}
	return nil
}

// mkdirFor creates the parent directory of path (0755).
func mkdirFor(path string) error {
	return os.MkdirAll(filepath.Dir(path), 0o755)
}

// writeFileIn writes data to path (creating parent directories) atomically.
func writeFileIn(path string, data []byte, perm os.FileMode) error {
	if err := mkdirFor(path); err != nil {
		return err
	}
	return writeFileAtomic(path, data, perm)
}
