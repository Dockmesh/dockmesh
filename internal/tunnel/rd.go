package tunnel

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/rancher/remotedialer"
)

// RDServer runs the same tunnel on rancher/remotedialer for comparison. Each
// pool slot registers as its own client key "<agent>#<slot>".
type RDServer struct {
	Key          ed25519.PrivateKey
	Authenticate func(*http.Request) (string, bool)
	Slots        int

	srv *remotedialer.Server
	rr  atomic.Uint64
}

func (s *RDServer) Handler() http.Handler {
	s.srv = remotedialer.New(func(r *http.Request) (string, bool, error) {
		agent, ok := s.Authenticate(r)
		if !ok {
			return "", false, nil
		}
		slot, err := strconv.Atoi(r.Header.Get("X-Tunnel-Slot"))
		if err != nil || slot < 0 || slot > 15 {
			return "", false, nil
		}
		return fmt.Sprintf("%s#%d", agent, slot), true, nil
	}, remotedialer.DefaultErrorWriter)
	return s.srv
}

// Dial picks a connected slot round robin and dials r through it.
func (s *RDServer) Dial(ctx context.Context, r Route) (net.Conn, error) {
	if r.Exp == 0 {
		r.Exp = time.Now().Add(time.Minute).Unix()
	}
	token, err := r.Sign(s.Key)
	if err != nil {
		return nil, err
	}
	n := max(s.Slots, 1)
	start := int(s.rr.Add(1) % uint64(n)) //nolint:gosec // n > 0
	for i := range n {
		key := fmt.Sprintf("%s#%d", r.Agent, (start+i)%n)
		if s.srv.HasSession(key) {
			return s.srv.Dialer(key)(ctx, "tcp", token)
		}
	}
	return nil, ErrNoSession
}

// RDAgent is the agent side of RDServer.
type RDAgent struct {
	URL    string
	Header http.Header
	TLS    *tls.Config
	Conns  int
	Auth   *Authorizer
	// Congestion sets the tunnel socket's congestion control (e.g. "bbr").
	Congestion string
}

func (a *RDAgent) Run(ctx context.Context) {
	n := max(a.Conns, 1)
	done := make(chan struct{}, n)
	for i := range n {
		go func() {
			a.slot(ctx, i)
			done <- struct{}{}
		}()
	}
	for range n {
		<-done
	}
}

func (a *RDAgent) slot(ctx context.Context, i int) {
	h := a.Header.Clone()
	h.Set("X-Tunnel-Slot", strconv.Itoa(i))
	d := &websocket.Dialer{TLSClientConfig: a.TLS, HandshakeTimeout: 10 * time.Second,
		NetDialContext: (&net.Dialer{Control: SocketControl(0, a.Congestion)}).DialContext}
	dial := func(ctx context.Context, _, token string) (net.Conn, error) {
		network, addr, err := a.Auth.Authorize(ctx, token)
		if err != nil {
			slog.Warn("tunnel dial refused", "err", err)
			return nil, err
		}
		var nd net.Dialer
		return nd.DialContext(ctx, network, addr)
	}
	// remotedialer asks the authorizer first; the real check happens in dial,
	// which sees the same address.
	allow := func(proto, address string) bool { return proto == "tcp" && address != "" }
	backoff := 250 * time.Millisecond
	for ctx.Err() == nil {
		started := time.Now()
		err := remotedialer.ConnectToProxyWithDialer(ctx, a.URL, h, allow, d, dial, nil)
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) > 10*time.Second {
			backoff = 250 * time.Millisecond
		}
		slog.Info("tunnel slot reconnecting", "slot", i, "err", err, "in", backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 10*time.Second)
	}
}

