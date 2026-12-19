//go:build !linux

package tunnel

import (
	"errors"
	"net"
	"syscall"
)

// Congestion names the congestion control tunnel sockets of this process
// use.
func Congestion() string { return "default" }

func tune(net.Conn) {}

func bindTo(string) func(string, string, syscall.RawConn) error {
	return func(string, string, syscall.RawConn) error {
		return errors.New("container targets need Linux")
	}
}

func bridgesNIC(string) bool { return true }
