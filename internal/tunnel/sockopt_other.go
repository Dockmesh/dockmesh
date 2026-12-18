//go:build !linux

package tunnel

import "syscall"

func SocketControl(int, string) func(string, string, syscall.RawConn) error { return nil }
