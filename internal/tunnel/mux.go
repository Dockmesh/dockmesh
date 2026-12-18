package tunnel

import (
	"fmt"
	"io"
	"net"
	"time"

	"github.com/hashicorp/yamux"
	"github.com/xtaci/smux"
)

// Multiplexer libraries the spike compares.
const (
	LibYamux = "yamux"
	LibSmux  = "smux"
	LibRD    = "remotedialer"
)

// Session is the part of a multiplexer session the tunnel uses.
type Session interface {
	Open() (net.Conn, error)
	Accept() (net.Conn, error)
	NumStreams() int
	IsClosed() bool
	Close() error
}

// MaxWindow caps the per-stream window; every stream may buffer this much.
const MaxWindow = 16 << 20

// MuxConfig tunes the multiplexer. Window is the per-stream receive window in
// bytes; it caps one stream's throughput at about Window/RTT.
type MuxConfig struct {
	Lib    string
	Window int
}

// NewSession starts a multiplexer on conn. The server side opens streams, the
// agent side accepts them.
func NewSession(conn io.ReadWriteCloser, cfg MuxConfig, opener bool) (Session, error) {
	switch cfg.Lib {
	case LibYamux:
		c := yamux.DefaultConfig()
		c.LogOutput = io.Discard
		c.KeepAliveInterval = 10 * time.Second
		c.ConnectionWriteTimeout = 10 * time.Second
		if cfg.Window > 0 {
			c.MaxStreamWindowSize = uint32(min(cfg.Window, MaxWindow)) //nolint:gosec // bounded by MaxWindow
		}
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
		return yamuxSession{s}, nil
	case LibSmux:
		c := smux.DefaultConfig()
		c.Version = 2
		c.KeepAliveInterval = 5 * time.Second
		c.KeepAliveTimeout = 20 * time.Second
		if cfg.Window > 0 {
			w := min(cfg.Window, MaxWindow)
			c.MaxStreamBuffer = w
			c.MaxReceiveBuffer = max(c.MaxReceiveBuffer, 16*w)
		}
		var s *smux.Session
		var err error
		if opener {
			s, err = smux.Client(conn, c)
		} else {
			s, err = smux.Server(conn, c)
		}
		if err != nil {
			return nil, err
		}
		return smuxSession{s}, nil
	default:
		return nil, fmt.Errorf("unknown mux library %q", cfg.Lib)
	}
}

type yamuxSession struct{ s *yamux.Session }

func (y yamuxSession) Open() (net.Conn, error)   { return y.s.Open() }
func (y yamuxSession) Accept() (net.Conn, error) { return y.s.Accept() }
func (y yamuxSession) NumStreams() int           { return y.s.NumStreams() }
func (y yamuxSession) IsClosed() bool            { return y.s.IsClosed() }
func (y yamuxSession) Close() error              { return y.s.Close() }

type smuxSession struct{ s *smux.Session }

func (m smuxSession) Open() (net.Conn, error)   { return m.s.OpenStream() }
func (m smuxSession) Accept() (net.Conn, error) { return m.s.AcceptStream() }
func (m smuxSession) NumStreams() int           { return m.s.NumStreams() }
func (m smuxSession) IsClosed() bool            { return m.s.IsClosed() }
func (m smuxSession) Close() error              { return m.s.Close() }
