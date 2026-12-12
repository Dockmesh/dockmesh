//go:build !linux && !darwin

// Package diskfree reports the free space of a directory's file system.
package diskfree

// Bytes is the space available in dir, ok=false when unknown.
func Bytes(string) (uint64, bool) { return 0, false }
