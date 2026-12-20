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

// SwarmDialer reaches Swarm services: it keeps the task lists of the
// targets in use and picks a node per connection.
type SwarmDialer interface {
	DialSwarm(ctx context.Context, t SwarmTarget) (net.Conn, error)
	// Use names the targets of enabled sites; the dialer stops watching
	// the others.
	Use(targets []SwarmTarget)
	Status(t SwarmTarget) *SwarmStatus
}

// SwarmStatus is where a Swarm target's connections can go.
type SwarmStatus struct {
	// Nodes are the nodes with running tasks the proxy routes to.
	Nodes []SwarmRouteNode `json:"nodes"`
	// Skipped are the nodes with running tasks it can't reach.
	Skipped []SwarmSkippedNode `json:"skipped"`
	// SnapshotAt is when the task list was read; empty before the first
	// read.
	SnapshotAt *time.Time `json:"snapshot_at,omitempty"`
	// Error is why the task list can't be read, e.g. no manager answers.
	Error string `json:"error,omitempty"`
}

// SwarmRouteNode is one node a Swarm target routes to.
type SwarmRouteNode struct {
	NodeID   string `json:"node_id"`
	HostID   string `json:"host_id"`
	Hostname string `json:"hostname,omitempty"`
	Tasks    int    `json:"tasks"`
	Active   int64  `json:"active"`
	// LastError is the last refusal or failure of a dial to this node.
	LastError string `json:"last_error,omitempty"`
}

// SwarmSkippedNode is a node whose tasks the proxy does not route to.
type SwarmSkippedNode struct {
	NodeID   string `json:"node_id"`
	HostID   string `json:"host_id,omitempty"`
	Hostname string `json:"hostname,omitempty"`
	Tasks    int    `json:"tasks"`
	Reason   string `json:"reason"`
}

// TunnelStats describes the traffic of one container or Swarm target
// since the server started.
type TunnelStats struct {
	Active      int64      `json:"active"`
	Total       int64      `json:"total"`
	Failed      int64      `json:"failed"`
	BytesIn     int64      `json:"bytes_in"`
	BytesOut    int64      `json:"bytes_out"`
	LastError   string     `json:"last_error,omitempty"`
	LastErrorAt *time.Time `json:"last_error_at,omitempty"`
	// Swarm is set for a Swarm target.
	Swarm *SwarmStatus `json:"swarm,omitempty"`
}

const (
	// dialTimeout bounds the tunnel dial of one proxied connection; Caddy
	// answers 502 when it fails.
	dialTimeout = 20 * time.Second
	// maxTargetConns bounds the open connections of one container or
	// Swarm target.
	maxTargetConns = 1024
)

// SetContainerDialer turns on container targets on agent hosts. Call it
// after SetAdminSocketDir: the forwarders' sockets live next to the admin
// socket.
func (s *Service) SetContainerDialer(d ContainerDialer) {
	s.fwd = newForwarder(s.adminSocketDir, d)
}

// SetSwarmDialer turns on Swarm targets. Call it after SetContainerDialer.
func (s *Service) SetSwarmDialer(d SwarmDialer) {
	s.swarm = d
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
	if s.fwd == nil {
		return
	}
	if t := s.tunnelTarget(*r); t != nil {
		r.Tunnel = s.fwd.stats(t.key)
		if r.Swarm != nil {
			r.Tunnel.Swarm = s.swarm.Status(*r.Swarm)
		}
	}
}

// tunnelTarget is a route's forwarder target: its key, and how a
// connection to it is opened. Nil for a plain upstream, or a Swarm target
// while Swarm targets are off.
func (s *Service) tunnelTarget(r Route) *fwdTarget {
	switch {
	case r.Target != nil:
		t := s.fwd.containerTarget(*r.Target)
		return &t
	case r.Swarm != nil && s.swarm != nil:
		t, sw := *r.Swarm, s.swarm
		return &fwdTarget{key: t.Upstream(), dial: func(ctx context.Context) (net.Conn, error) {
			return sw.DialSwarm(ctx, t)
		}}
	}
	return nil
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
		if !out[i].Enabled {
			continue
		}
		t := s.tunnelTarget(out[i])
		if t == nil {
			continue
		}
		if err := s.fwd.open(*t); err != nil {
			slog.Warn("proxy: tunnel target socket", "host", out[i].Host, "err", err)
			continue
		}
		out[i].dial = caddyDial(t.key)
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
	keep := map[string]bool{}
	var swarm []SwarmTarget
	for _, r := range loaded {
		if !r.Enabled {
			continue
		}
		if t := s.tunnelTarget(r); t != nil {
			keep[t.key] = true
		}
		if r.Swarm != nil {
			swarm = append(swarm, *r.Swarm)
		}
	}
	s.fwd.retain(keep)
	if s.swarm != nil {
		s.swarm.Use(swarm)
	}
}

// previewDialable shows the dial address the site gets without opening
// anything.
func (s *Service) previewDialable(r Route) []Route {
	if s.fwd != nil {
		if t := s.tunnelTarget(r); t != nil {
			r.dial = caddyDial(t.key)
		}
	}
	return []Route{r}
}

// socketName is the forwarder socket of the target with upstream key, the
// same across restarts. Callers pick container and service names, so the
// name keeps 128 bits of the hash.
func socketName(key string) string {
	sum := sha256.Sum256([]byte(key))
	return "t-" + hex.EncodeToString(sum[:16]) + ".sock"
}

// socketNameLen is the length of every socketName.
const socketNameLen = len("t-") + 32 + len(".sock")

// caddyDial is how Caddy, which sees the socket directory at
// adminMountDir, dials the forwarder of the target with upstream key.
func caddyDial(key string) string {
	return "unix/" + adminMountDir + "/" + socketName(key)
}

// fwdTarget is one forwarder target: key is its upstream, host the agent
// host of a container target.
type fwdTarget struct {
	key  string
	host string
	dial func(ctx context.Context) (net.Conn, error)
}

// forwarder gives every container and Swarm target a unix socket in the
// admin socket directory, which is mounted into the Caddy container and
// private to Dockmesh's user, and carries each connection Caddy makes
// through the agent tunnel. Only Caddy and root can connect, and no route
// can name the socket, since upstreams are host:port.
type forwarder struct {
	dir  string
	dial ContainerDialer

	mu        sync.Mutex
	listeners map[string]*targetListener
}

type targetListener struct {
	ln      net.Listener
	path    string
	target  fwdTarget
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
	return &forwarder{dir: dir, dial: dial, listeners: map[string]*targetListener{}}
}

func (f *forwarder) containerTarget(t ContainerTarget) fwdTarget {
	return fwdTarget{key: t.Upstream(), host: t.HostID, dial: func(ctx context.Context) (net.Conn, error) {
		return f.dial(ctx, t.HostID, t.Container, t.Port)
	}}
}

// open starts the forwarder of t unless it runs.
func (f *forwarder) open(t fwdTarget) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listeners[t.key] != nil {
		return nil
	}
	if f.dir == "" {
		return errors.New("no socket directory")
	}
	path := filepath.Join(f.dir, socketName(t.key))
	if len(path) > maxSocketPath {
		return errors.New("the data directory is too long for the forwarder's unix socket path")
	}
	for other, l := range f.listeners {
		if l.path == path && other != t.key {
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
	l := &targetListener{ln: ln, path: path, target: t, conns: map[net.Conn]struct{}{}}
	f.listeners[t.key] = l
	go l.serve()
	return nil
}

// retain closes the forwarders of targets not in keep.
func (f *forwarder) retain(keep map[string]bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for t, l := range f.listeners {
		if !keep[t] {
			l.close()
			delete(f.listeners, t)
		}
	}
}

func (f *forwarder) stats(key string) *TunnelStats {
	f.mu.Lock()
	l := f.listeners[key]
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
	for _, l := range f.listeners {
		if l.target.host != "" {
			out[l.target.host] = true
		}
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
				slog.Warn("proxy tunnel listener", "target", l.target.key, "err", err)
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
		l.fail(c, "too many open connections to this target")
		return
	}
	defer l.untrack(c)
	ctx, cancel := context.WithTimeout(context.Background(), dialTimeout)
	up, err := l.target.dial(ctx)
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

// TargetError is a failure the Swarm dialer words for the site.
type TargetError struct{ Reason string }

func (e TargetError) Error() string { return e.Reason }

// dialFailure is the reason shown on the site: the agent's refusal, which
// is one of its fixed messages, the Swarm dialer's reason, or a fixed text
// for the rest.
func dialFailure(err error) string {
	var refused tunnel.DialRefused
	var target TargetError
	switch {
	case errors.As(err, &refused):
		return refused.Error()
	case errors.As(err, &target):
		return target.Reason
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
