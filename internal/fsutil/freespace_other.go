//go:build !darwin && !linux && !windows

package fsutil

import "errors"

func freeSpace(string) (uint64, error) {
	return 0, errors.New("fsutil: free space is not supported on this platform")
}
