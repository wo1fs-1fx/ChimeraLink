package fsutil

import (
	"errors"
	"os"
	"path/filepath"
)

// FreeSpace returns the bytes available to the current user on the filesystem holding
// dir (unix: statfs Bavail*Bsize; windows: GetDiskFreeSpaceEx). If dir does not exist
// yet, the nearest existing ancestor is used.
func FreeSpace(dir string) (uint64, error) {
	p, err := existingDir(dir)
	if err != nil {
		return 0, err
	}
	return freeSpace(p)
}

// existingDir returns the nearest existing directory at or above dir (the parent
// when dir names an existing file).
func existingDir(dir string) (string, error) {
	if dir == "" {
		return "", errors.New("fsutil: empty path")
	}
	p, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	for {
		if fi, err := os.Stat(p); err == nil {
			if fi.IsDir() {
				return p, nil
			}
		}
		parent := filepath.Dir(p)
		if parent == p {
			return "", errors.New("fsutil: no existing folder at or above " + dir)
		}
		p = parent
	}
}
