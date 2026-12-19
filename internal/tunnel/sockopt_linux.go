package tunnel

import (
	"net"
	"os"
	"slices"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

const (
	availableCC = "/proc/sys/net/ipv4/tcp_available_congestion_control"
	allowedCC   = "/proc/sys/net/ipv4/tcp_allowed_congestion_control"
	defaultCC   = "/proc/sys/net/ipv4/tcp_congestion_control"
)

func procList(path string) []string {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	return strings.Fields(string(b))
}

// useBBR reports whether a tunnel socket can get BBR without changing the
// host: the kernel must already list it (asking for an algorithm that is not
// loaded makes a privileged process load its module, and Dockmesh never
// loads kernel modules), and a process without root may only pick the
// algorithms the host allows.
func useBBR() bool {
	if !slices.Contains(procList(availableCC), "bbr") {
		return false
	}
	return os.Geteuid() == 0 || slices.Contains(procList(allowedCC), "bbr")
}

// Congestion names the congestion control tunnel sockets of this process
// use.
func Congestion() string {
	if useBBR() {
		return "bbr"
	}
	if l := procList(defaultCC); len(l) == 1 {
		return l[0]
	}
	return "default"
}

// tune sets TCP_NOTSENT_LOWAT and, when useBBR allows it, BBR on a tunnel
// socket. Errors leave the kernel defaults; the tunnel works without both.
func tune(c net.Conn) {
	tc, ok := c.(*net.TCPConn)
	if !ok {
		return
	}
	rc, err := tc.SyscallConn()
	if err != nil {
		return
	}
	bbr := useBBR()
	_ = rc.Control(func(fd uintptr) {
		s := int(fd) //nolint:gosec // fd fits int
		_ = unix.SetsockoptInt(s, unix.IPPROTO_TCP, unix.TCP_NOTSENT_LOWAT, NotSentLowat)
		if bbr {
			_ = unix.SetsockoptString(s, unix.IPPROTO_TCP, unix.TCP_CONGESTION, "bbr")
		}
	})
}

// bindTo binds a dial to the bridge interface, so a container address can
// only be reached through its bridge and never through a LAN route that
// happens to cover the same address.
func bindTo(iface string) func(string, string, syscall.RawConn) error {
	return func(_, _ string, rc syscall.RawConn) error {
		var serr error
		err := rc.Control(func(fd uintptr) {
			serr = unix.SetsockoptString(int(fd), unix.SOL_SOCKET, unix.SO_BINDTODEVICE, iface) //nolint:gosec // fd fits int
		})
		if err != nil {
			return err
		}
		return serr
	}
}

// bridgesNIC reports whether bridge has a port that is a real network
// device. Docker's bridges only hold veth pairs; a network can name an
// existing LAN bridge with com.docker.network.bridge.name, and a dial bound
// to that would reach the LAN. Fails closed when the ports can't be read.
func bridgesNIC(bridge string) bool {
	if strings.ContainsAny(bridge, "/.") {
		return true
	}
	ports, err := os.ReadDir("/sys/class/net/" + bridge + "/brif")
	if err != nil {
		return true
	}
	for _, p := range ports {
		if _, err := os.Stat("/sys/class/net/" + p.Name() + "/device"); err == nil {
			return true
		}
	}
	return false
}
