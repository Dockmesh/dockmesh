package proxy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dockmesh/dockmesh/internal/tunnel"
)

// ContainerDialer opens a connection to a container on an agent host.
type ContainerDialer func(ctx context.Context, hostID, container string, port int) (net.Conn, error)

// TunnelStats describes the traffic of one container target since the
// server started.
type TunnelStats struct {
	Active      int64      `json:"active"`
	Total       int64      `json:"total"`
	Failed      int64      `json:"failed"`
	BytesIn     int64      `json:"bytes_in"`
	BytesOut    int64      `json:"bytes_out"`
	LastError   string     `json:"last_error,omitempty"`
	LastErrorAt *time.Time `json:"last_error_at,omitempty"`
}

const (
	// dialTimeout bounds the tunnel dial of one proxied connection; Caddy
	// answers 502 when it fails.
	dialTimeout = 20 * time.Second
	// maxTargetConns bounds the open connections of one container target.
	maxTargetConns = 1024
)

// SetContainerDialer turns on container targets on agent hosts. Call it
// after SetAdminSocketDir: the forwarders' sockets live next to the admin
// socket.
func (s *Service) SetContainerDialer(d ContainerDialer) {
	s.fwd = newForwarder(s.adminSocketDir, d)
}

// TunnelHosts returns the hosts that container targets with an open
// forwarder point at.
func (s *Service) TunnelHosts() map[string]bool {
	if s.fwd == nil {
		return nil
	}
	return s.fwd.hosts()
}

func (s *Service) addTunnelStats(r *Route) {
	if r.Target != nil && s.fwd != nil {
		r.Tunnel = s.fwd.stats(*r.Target)
	}
}

// dialable returns routes with the forwarder socket of every enabled
// container target as their dial address, opening sockets as needed. A
// target without a forwarder has no dial address, which buildConfig
// refuses like any invalid upstream.
func (s *Service) dialable(routes []Route) []Route {
	if s.fwd == nil {
		return routes
	}
	out := make([]Route, len(routes))
	copy(out, routes)
	for i := range out {
		t := out[i].Target
		if t == nil || !out[i].Enabled {
			continue
		}
		if err := s.fwd.open(*t); err != nil {
			slog.Warn("proxy: container target socket", "host", out[i].Host, "err", err)
			continue
		}
		out[i].dial = caddyDial(*t)
	}
	return out
}

// retainTargets closes the forwarders, and the connections they carry, of
// targets that no enabled route in loaded uses. Called only once Caddy
// runs the config built from loaded.
func (s *Service) retainTargets(loaded []Route) {
	if s.fwd == nil {
		return
	}
	keep := map[ContainerTarget]bool{}
	for _, r := range loaded {
		if r.Target != nil && r.Enabled {
			keep[*r.Target] = true
		}
	}
	s.fwd.retain(keep)
}

// previewDialable shows the dial address the site gets without opening
// anything.
func (s *Service) previewDialable(r Route) []Route {
	if r.Target != nil && s.fwd != nil {
		r.dial = caddyDial(*r.Target)
	}
	return []Route{r}
}

// socketName is the forwarder socket of t, the same across restarts.
// Callers pick container names, so the name keeps 128 bits of the hash.
func socketName(t ContainerTarget) string {
	sum := sha256.Sum256([]byte(t.Upstream()))
	return "t-" + hex.EncodeToString(sum[:16]) + ".sock"
}

// socketNameLen is the length of every socketName.
const socketNameLen = len("t-") + 32 + len(".sock")

// caddyDial is how Caddy, which sees the socket directory at
// adminMountDir, dials the forwarder of t.
func caddyDial(t ContainerTarget) string {
	return "unix/" + adminMountDir + "/" + socketName(t)
}

// forwarder gives every container target a unix socket in the admin
// socket directory, which is mounted into the Caddy container and private
// to Dockmesh's user, and carries each connection Caddy makes through the
// agent tunnel. Only Caddy and root can connect, and no route can name the
// socket, since upstreams are host:port.
type forwarder struct {
	dir  string
	dial ContainerDialer

	mu        sync.Mutex
	listeners map[ContainerTarget]*targetListener
}

type targetListener struct {
	ln      net.Listener
	path    string
	target  ContainerTarget
	dial    ContainerDialer
	active  atomic.Int64
	total   atomic.Int64
	failed  atomic.Int64
	in, out atomic.Int64

	mu      sync.Mutex
	conns   map[net.Conn]struct{}
	closed  bool
	lastErr string
	errAt   time.Time
}

func newForwarder(dir string, dial ContainerDialer) *forwarder {
	return &forwarder{dir: dir, dial: dial, listeners: map[ContainerTarget]*targetListener{}}
}

// open starts the forwarder of t unless it runs.
func (f *forwarder) open(t ContainerTarget) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listeners[t] != nil {
		return nil
	}
	if f.dir == "" {
		return errors.New("no socket directory")
	}
	path := filepath.Join(f.dir, socketName(t))
	if len(path) > maxSocketPath {
		return errors.New("the data directory is too long for the forwarder's unix socket path")
	}
	for other, l := range f.listeners {
		if l.path == path && other != t {
			return errors.New("socket name taken by another target")
		}
	}
	// A socket left by an earlier run of the server.
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return err
	}
	l := &targetListener{ln: ln, path: path, target: t, dial: f.dial, conns: map[net.Conn]struct{}{}}
	f.listeners[t] = l
	go l.serve()
	return nil
}

// retain closes the forwarders of targets not in keep.
func (f *forwarder) retain(keep map[ContainerTarget]bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for t, l := range f.listeners {
		if !keep[t] {
			l.close()
			delete(f.listeners, t)
		}
	}
}

func (f *forwarder) stats(t ContainerTarget) *TunnelStats {
	f.mu.Lock()
	l := f.listeners[t]
	f.mu.Unlock()
	if l == nil {
		return &TunnelStats{}
	}
	st := &TunnelStats{
		Active: l.active.Load(), Total: l.total.Load(), Failed: l.failed.Load(),
		BytesIn: l.in.Load(), BytesOut: l.out.Load(),
	}
	l.mu.Lock()
	if l.lastErr != "" {
		at := l.errAt
		st.LastError, st.LastErrorAt = l.lastErr, &at
	}
	l.mu.Unlock()
	return st
}

// hosts returns the hosts that have container targets.
func (f *forwarder) hosts() map[string]bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]bool{}
	for t := range f.listeners {
		out[t.HostID] = true
	}
	return out
}

// close stops accepting, ends every connection it carries and removes the
// socket.
func (l *targetListener) close() {
	_ = l.ln.Close()
	l.mu.Lock()
	l.closed = true
	for c := range l.conns {
		_ = c.Close()
	}
	l.mu.Unlock()
	_ = os.Remove(l.path)
}

func (l *targetListener) serve() {
	for {
		c, err := l.ln.Accept()
		if err != nil {
			if !errors.Is(err, net.ErrClosed) {
				slog.Warn("proxy tunnel listener", "target", l.target.Upstream(), "err", err)
			}
			return
		}
		l.total.Add(1)
		go l.forward(c)
	}
}

// track registers c so close can end it; false when the listener closed
// or carries maxTargetConns already.
func (l *targetListener) track(c net.Conn) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed || len(l.conns) >= maxTargetConns {
		return false
	}
	l.conns[c] = struct{}{}
	return true
}

func (l *targetListener) untrack(c net.Conn) {
	l.mu.Lock()
	delete(l.conns, c)
	l.mu.Unlock()
}

func (l *targetListener) fail(c net.Conn, reason string) {
	l.failed.Add(1)
	l.mu.Lock()
	l.lastErr, l.errAt = reason, time.Now().UTC()
	l.mu.Unlock()
	_ = c.Close()
}

func (l *targetListener) forward(c net.Conn) {
	if !l.track(c) {
		l.fail(c, "too many open connections to this container")
		return
	}
	defer l.untrack(c)
	ctx, cancel := context.WithTimeout(context.Background(), dialTimeout)
	up, err := l.dial(ctx, l.target.HostID, l.target.Container, l.target.Port)
	cancel()
	if err != nil {
		l.fail(c, dialFailure(err))
		return
	}
	l.mu.Lock()
	closed := l.closed
	if !closed {
		l.conns[up] = struct{}{}
	}
	l.mu.Unlock()
	if closed {
		_ = up.Close()
		_ = c.Close()
		return
	}
	defer l.untrack(up)
	l.active.Add(1)
	defer l.active.Add(-1)
	tunnel.Splice(countingConn{Conn: c, read: &l.in}, countingConn{Conn: up, read: &l.out}, tunnel.IdleTimeout)
}

// dialFailure is the reason shown on the site: the agent's refusal, which
// is one of its fixed messages, or a fixed text for the rest.
func dialFailure(err error) string {
	var refused tunnel.DialRefused
	switch {
	case errors.As(err, &refused):
		return refused.Error()
	case errors.Is(err, tunnel.ErrNoSession), errors.Is(err, tunnel.ErrBusy):
		return err.Error()
	case errors.Is(err, context.DeadlineExceeded):
		return "the agent did not answer in time"
	}
	slog.Debug("proxy tunnel dial", "err", err)
	return "the tunnel to the host is not available"
}

// countingConn adds the bytes read from Conn to read.
type countingConn struct {
	net.Conn
	read *atomic.Int64
}

func (c countingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.read.Add(int64(n))
	return n, err
}
