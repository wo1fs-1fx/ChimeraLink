//go:build !unix && !windows

package transfer

func renameNoReplace(src, dst string) error { return renameCheckFirst(src, dst) }

func isCrossDevice(error) bool { return false }

func isDiskFull(error) bool { return false }

func hideFile(string) {}
