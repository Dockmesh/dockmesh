package tunnel

import (
	"syscall"

	"golang.org/x/sys/unix"
)

// SocketControl returns a net.Dialer / net.ListenConfig Control func that sets
// TCP_NOTSENT_LOWAT (lowat > 0) and the congestion control algorithm (cc != "").
// Sockets accepted from a listener inherit the listener's algorithm.
func SocketControl(lowat int, cc string) func(string, string, syscall.RawConn) error {
	if lowat <= 0 && cc == "" {
		return nil
	}
	return func(_, _ string, rc syscall.RawConn) error {
		var serr error
		err := rc.Control(func(fd uintptr) {
			if lowat > 0 {
				serr = unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_NOTSENT_LOWAT, lowat) //nolint:gosec // fd fits int
			}
			if serr == nil && cc != "" {
				serr = unix.SetsockoptString(int(fd), unix.IPPROTO_TCP, unix.TCP_CONGESTION, cc) //nolint:gosec // fd fits int
			}
		})
		if err != nil {
			return err
		}
		return serr
	}
}
