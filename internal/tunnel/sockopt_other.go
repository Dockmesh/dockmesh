//go:build !linux

package tunnel

import "net"

// Congestion names the congestion control tunnel sockets of this process
// use.
func Congestion() string { return "default" }

func tune(net.Conn) {}
