package tunnel

import (
	"context"
	"crypto/ed25519"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

var (
	// ErrNoSession is returned when the agent has no tunnel connection.
	ErrNoSession = errors.New("the host has no tunnel connection (agent offline or too old)")
	// ErrBusy is returned when every connection of the agent carries
	// MaxStreamsPerSession streams.
	ErrBusy = errors.New("the host's tunnel is at its stream limit")
)

// Server holds the tunnel pools of all agents and dials through them.
type Server struct {
	key ed25519.PrivateKey

	mu    sync.Mutex
	pools map[string]*pool
}

type pool struct {
	sessions []Session
	// reserved counts upgrades in progress, so concurrent upgrades can't
	// push the pool past PoolSize.
	reserved int
	cc       string
}

// NewServer makes a server with a fresh route signing key.
func NewServer() (*Server, error) {
	key, err := NewRouteKey()
	if err != nil {
		return nil, err
	}
	return &Server{key: key, pools: map[string]*pool{}}, nil
}

// PublicKey is what agents verify routes with.
func (s *Server) PublicKey() ed25519.PublicKey { return s.key.Public().(ed25519.PublicKey) }

var upgrader = websocket.Upgrader{ReadBufferSize: 64 << 10, WriteBufferSize: 64 << 10}

// Serve upgrades r into one tunnel connection of agent and blocks until the
// connection or the agent's control session (done) ends. The caller has
// authenticated the agent; Serve only enforces the pool size.
func (s *Server) Serve(w http.ResponseWriter, r *http.Request, agent string, done <-chan struct{}) {
	if !s.reserve(agent) {
		http.Error(w, "tunnel pool full", http.StatusTooManyRequests)
		return
	}
	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		s.release(agent, nil)
		return
	}
	if tc, ok := ws.NetConn().(interface{ NetConn() net.Conn }); ok {
		tune(tc.NetConn())
	}
	sess, err := newSession(newWSConn(ws), true)
	if err != nil {
		_ = ws.Close()
		s.release(agent, nil)
		return
	}
	s.release(agent, sess)
	s.setCongestion(agent, r.Header.Get(CongestionHeader))
	defer s.remove(agent, sess)
	defer sess.Close()
	// The agent never opens streams; refuse any it tries.
	go func() {
		for {
			st, err := sess.Accept()
			if err != nil {
				return
			}
			_ = st.Close()
		}
	}()
	select {
	case <-sess.CloseChan():
	case <-done:
	case <-r.Context().Done():
	}
}

func (s *Server) reserve(agent string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.pools[agent]
	if p == nil {
		p = &pool{}
		s.pools[agent] = p
	}
	if len(p.sessions)+p.reserved >= PoolSize {
		return false
	}
	p.reserved++
	return true
}

// release ends a reservation and adds sess to the pool when it is not nil.
func (s *Server) release(agent string, sess Session) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.pools[agent]
	p.reserved--
	if sess != nil {
		p.sessions = append(p.sessions, sess)
	}
	s.dropEmpty(agent, p)
}

func (s *Server) remove(agent string, sess Session) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.pools[agent]
	if p == nil {
		return
	}
	for i, x := range p.sessions {
		if x == sess {
			p.sessions = append(p.sessions[:i:i], p.sessions[i+1:]...)
			break
		}
	}
	s.dropEmpty(agent, p)
}

func (s *Server) dropEmpty(agent string, p *pool) {
	if len(p.sessions) == 0 && p.reserved == 0 {
		delete(s.pools, agent)
	}
}

func (s *Server) setCongestion(agent, cc string) {
	if len(cc) > 32 {
		cc = cc[:32]
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if p := s.pools[agent]; p != nil {
		p.cc = cc
	}
}

// Status describes an agent's tunnel pool.
type Status struct {
	Connections int    `json:"connections"`
	Streams     int    `json:"streams"`
	Congestion  string `json:"congestion,omitempty"`
}

// Status returns the pool state of agent; zero when it has none.
func (s *Server) Status(agent string) Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.pools[agent]
	if p == nil {
		return Status{}
	}
	st := Status{Congestion: p.cc}
	for _, x := range p.sessions {
		if !x.IsClosed() {
			st.Connections++
			st.Streams += x.NumStreams()
		}
	}
	return st
}

var rr atomic.Uint64

// pick returns the open session with the fewest streams; ties rotate.
func (s *Server) pick(agent string) (Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.pools[agent]
	if p == nil || len(p.sessions) == 0 {
		return nil, ErrNoSession
	}
	n := len(p.sessions)
	start := int(rr.Add(1) % uint64(n)) //nolint:gosec // n > 0 and small
	var best Session
	for i := range n {
		c := p.sessions[(start+i)%n]
		if c.IsClosed() {
			continue
		}
		if best == nil || c.NumStreams() < best.NumStreams() {
			best = c
		}
	}
	if best == nil {
		return nil, ErrNoSession
	}
	if best.NumStreams() >= MaxStreamsPerSession {
		return nil, ErrBusy
	}
	return best, nil
}

// Dial opens a stream to port of container on agent. The returned error is
// a DialRefused when the agent's checks refused the target.
func (s *Server) Dial(ctx context.Context, agent, container string, port int) (net.Conn, error) {
	return s.dial(ctx, Route{Agent: agent, Container: container, Port: port})
}

// SwarmTarget names a Swarm service's running tasks on one node.
type SwarmTarget struct {
	Cluster string
	Node    string
	Service string
	// Tasks are the full container IDs of the tasks, at most MaxGrantTasks.
	Tasks []string
}

// DialSwarm opens a stream to port of one of t's tasks through agent, which
// must run on t.Node and advertise CapTunnelSwarm.
func (s *Server) DialSwarm(ctx context.Context, agent string, t SwarmTarget, port int) (net.Conn, error) {
	if len(t.Tasks) == 0 || len(t.Tasks) > MaxGrantTasks {
		return nil, ErrBadSwarmTask
	}
	return s.dial(ctx, Route{Agent: agent, Kind: RouteSwarmTask, Cluster: t.Cluster, Node: t.Node, Service: t.Service, Tasks: t.Tasks, Port: port})
}

func (s *Server) dial(ctx context.Context, r Route) (net.Conn, error) {
	agent := r.Agent
	sess, err := s.pick(agent)
	if err != nil {
		return nil, err
	}
	token, err := r.Sign(s.key, time.Now())
	if err != nil {
		return nil, err
	}
	st, err := sess.Open()
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(20 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = st.SetDeadline(deadline)
	stop := context.AfterFunc(ctx, func() { _ = st.Close() })
	defer stop()
	if err := writeRequest(st, token); err != nil {
		_ = st.Close()
		return nil, err
	}
	if err := readReply(st); err != nil {
		_ = st.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var refused DialRefused
		if !errors.As(err, &refused) {
			slog.Debug("tunnel dial", "agent", agent, "err", err)
		}
		return nil, err
	}
	_ = st.SetDeadline(time.Time{})
	return st, nil
}
