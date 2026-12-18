package tunnel

import (
	"syscall"

	"golang.org/x/sys/unix"
)

func lowatControl(n int) func(string, string, syscall.RawConn) error {
	if n <= 0 {
		return nil
	}
	return func(_, _ string, rc syscall.RawConn) error {
		var serr error
		err := rc.Control(func(fd uintptr) {
			serr = unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_NOTSENT_LOWAT, n) //nolint:gosec // fd fits int
		})
		if err != nil {
			return err
		}
		return serr
	}
}
