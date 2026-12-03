//go:build unix && !linux && !darwin

package transfer

func renameNoReplace(src, dst string) error { return renameCheckFirst(src, dst) }
