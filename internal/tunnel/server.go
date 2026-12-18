package tunnel

import (
	"context"
	"crypto/ed25519"
	"crypto/subtle"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

// ErrNoSession is returned when the agent has no tunnel connection.
var ErrNoSession = errors.New("agent has no tunnel session")

// Server accepts agent tunnel connections and dials through them.
type Server struct {
	Mux MuxConfig
	Key ed25519.PrivateKey
	// Authenticate maps the upgrade request to an agent ID.
	Authenticate func(*http.Request) (string, bool)

	mu    sync.Mutex
	pools map[string][]Session
	rr    atomic.Uint64
}

var tunnelUpgrader = websocket.Upgrader{ReadBufferSize: 64 << 10, WriteBufferSize: 64 << 10}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	agent, ok := s.Authenticate(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	ws, err := tunnelUpgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	sess, err := NewSession(NewWSConn(ws), s.Mux, true)
	if err != nil {
		_ = ws.Close()
		return
	}
	s.add(agent, sess)
	slog.Info("tunnel session up", "agent", agent, "pool", s.PoolSize(agent))
	for !sess.IsClosed() {
		time.Sleep(200 * time.Millisecond)
	}
	s.remove(agent, sess)
	slog.Info("tunnel session down", "agent", agent, "pool", s.PoolSize(agent))
}

func (s *Server) add(agent string, sess Session) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pools == nil {
		s.pools = map[string][]Session{}
	}
	s.pools[agent] = append(s.pools[agent], sess)
}

func (s *Server) remove(agent string, sess Session) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.pools[agent]
	for i, x := range p {
		if x == sess {
			s.pools[agent] = append(p[:i:i], p[i+1:]...)
			break
		}
	}
}

// PoolSize returns the number of live sessions of agent.
func (s *Server) PoolSize(agent string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.pools[agent])
}

// Kick closes every session of agent, as a dropped link would.
func (s *Server) Kick(agent string) int {
	s.mu.Lock()
	p := append([]Session(nil), s.pools[agent]...)
	s.mu.Unlock()
	for _, sess := range p {
		_ = sess.Close()
	}
	return len(p)
}

// pick returns the session with the fewest open streams; ties go round robin.
func (s *Server) pick(agent string) Session {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.pools[agent]
	if len(p) == 0 {
		return nil
	}
	start := int(s.rr.Add(1) % uint64(len(p)))
	best := p[start]
	for i := 1; i < len(p); i++ {
		c := p[(start+i)%len(p)]
		if c.IsClosed() {
			continue
		}
		if best.IsClosed() || c.NumStreams() < best.NumStreams() {
			best = c
		}
	}
	if best.IsClosed() {
		return nil
	}
	return best
}

// Dial opens a stream to the target r names on agent r.Agent.
func (s *Server) Dial(ctx context.Context, r Route) (net.Conn, error) {
	sess := s.pick(r.Agent)
	if sess == nil {
		return nil, ErrNoSession
	}
	if r.Exp == 0 {
		r.Exp = time.Now().Add(time.Minute).Unix()
	}
	token, err := r.Sign(s.Key)
	if err != nil {
		return nil, err
	}
	st, err := sess.Open()
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(10 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = st.SetDeadline(deadline)
	if err := writeRequest(st, token); err != nil {
		_ = st.Close()
		return nil, err
	}
	if err := readReply(st); err != nil {
		_ = st.Close()
		return nil, err
	}
	_ = st.SetDeadline(time.Time{})
	return st, nil
}

// AuthenticateBearer is the spike's agent authentication: a shared token plus
// the agent ID in a header, so anyone with the token can claim any agent. Not
// for production use; an empty token rejects everything.
func AuthenticateBearer(token string) func(*http.Request) (string, bool) {
	want := []byte("Bearer " + token)
	return func(r *http.Request) (string, bool) {
		if token == "" {
			return "", false
		}
		got := []byte(r.Header.Get("Authorization"))
		if subtle.ConstantTimeCompare(got, want) != 1 {
			return "", false
		}
		id := r.Header.Get("X-Agent-ID")
		return id, id != ""
	}
}
