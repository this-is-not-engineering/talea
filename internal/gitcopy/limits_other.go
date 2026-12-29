//go:build !linux

package gitcopy

// limit does nothing: a build for another system is for tests only.
func limit(int, uint64) error { return nil }

func memoryLimit() uint64 { return 0 }
