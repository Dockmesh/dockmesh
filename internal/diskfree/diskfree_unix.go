//go:build linux || darwin

// Package diskfree reports the free space of a directory's file system.
package diskfree

import "syscall"

// Bytes is the space available in dir, ok=false when unknown.
func Bytes(dir string) (uint64, bool) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, false
	}
	return uint64(st.Bavail) * uint64(st.Bsize), true //nolint:gosec,unconvert // block sizes are positive; field types differ per OS
}
