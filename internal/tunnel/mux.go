package tunnel

import (
	"io"
	"net"
	"time"

	"github.com/hashicorp/yamux"
)

// Session is the part of a multiplexer session the tunnel uses, so the
// multiplexer can be swapped without touching the pool or the dial path.
type Session interface {
	Open() (net.Conn, error)
	Accept() (net.Conn, error)
	NumStreams() int
	IsClosed() bool
	CloseChan() <-chan struct{}
	Close() error
}

// newSession starts yamux on conn. The server opens streams, the agent
// accepts them.
func newSession(conn io.ReadWriteCloser, opener bool) (Session, error) {
	c := yamux.DefaultConfig()
	c.LogOutput = io.Discard
	c.KeepAliveInterval = 15 * time.Second
	c.ConnectionWriteTimeout = 15 * time.Second
	c.MaxStreamWindowSize = Window
	c.AcceptBacklog = 64
	var s *yamux.Session
	var err error
	if opener {
		s, err = yamux.Client(conn, c)
	} else {
		s, err = yamux.Server(conn, c)
	}
	if err != nil {
		return nil, err
	}
	return s, nil
}
