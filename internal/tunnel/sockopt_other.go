//go:build !linux

package tunnel

import "syscall"

func lowatControl(int) func(string, string, syscall.RawConn) error { return nil }
