package agents

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dockmesh/dockmesh/internal/tunnel"
	"github.com/gorilla/websocket"
)

type tunnelEnv struct {
	svc  *Service
	url  string
	root *x509.CertPool
}

func newTunnelEnv(t *testing.T) *tunnelEnv {
	t.Helper()
	svc, mgr := newTestService(t)
	ts, err := tunnel.NewServer()
	if err != nil {
		t.Fatal(err)
	}
	svc.SetTunnel(ts)
	cfg, err := ServerTLSConfig(mgr)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle(TunnelPath, TunnelHandler(svc))
	base := serveListenerTLS(t, cfg, mux)
	return &tunnelEnv{svc: svc, url: "wss" + strings.TrimPrefix(base, "https") + TunnelPath, root: mgr.CACertPool()}
}

// enrolled creates a host and returns its ID and the client TLS config its
// agent would use.
func (e *tunnelEnv) enrolled(t *testing.T, name string) (string, *tls.Config) {
	t.Helper()
	ctx := context.Background()
	res, err := e.svc.Create(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	er, err := e.svc.Enroll(ctx, enrollReq(res.Token))
	if err != nil {
		t.Fatal(err)
	}
	pair, err := tls.X509KeyPair([]byte(er.ClientCert), []byte(er.ClientKey))
	if err != nil {
		t.Fatal(err)
	}
	return res.Agent.ID, &tls.Config{RootCAs: e.root, Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}
}

func (e *tunnelEnv) online(id string, caps ...string) *ConnectedAgent {
	ag := newConnectedAgent(id, "edge", func() {})
	ag.Hello = HelloPayload{ProtocolVersion: ProtocolVersion, Capabilities: caps}
	e.svc.mu.Lock()
	e.svc.connected[id] = ag
	e.svc.mu.Unlock()
	return ag
}

func (e *tunnelEnv) dialStatus(t *testing.T, cfg *tls.Config) int {
	t.Helper()
	d := websocket.Dialer{TLSClientConfig: cfg, HandshakeTimeout: 5 * time.Second}
	ws, resp, err := d.Dial(e.url, nil)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err == nil {
		_ = ws.Close()
		return http.StatusSwitchingProtocols
	}
	if resp == nil {
		t.Fatalf("dial: %v", err)
	}
	return resp.StatusCode
}

func TestTunnelHandlerRefuses(t *testing.T) {
	e := newTunnelEnv(t)
	id, cfg := e.enrolled(t, "edge-1")
	revokedID, revokedCfg := e.enrolled(t, "edge-2")
	e.online(revokedID, CapTunnel)
	if _, err := e.svc.db.Exec(`UPDATE agents SET status = 'revoked' WHERE id = ?`, revokedID); err != nil {
		t.Fatal(err)
	}
	noCert := &tls.Config{RootCAs: e.root, MinVersion: tls.VersionTLS12}

	if got := e.dialStatus(t, noCert); got != http.StatusUnauthorized {
		t.Errorf("no client cert: status %d, want 401", got)
	}
	if got := e.dialStatus(t, cfg); got != http.StatusConflict {
		t.Errorf("no control session: status %d, want 409", got)
	}
	e.online(id)
	if got := e.dialStatus(t, cfg); got != http.StatusConflict {
		t.Errorf("session without the tunnel capability: status %d, want 409", got)
	}
	if got := e.dialStatus(t, revokedCfg); got != http.StatusForbidden {
		t.Errorf("revoked host: status %d, want 403", got)
	}
}

func TestTunnelIdentityFromCertificate(t *testing.T) {
	e := newTunnelEnv(t)
	id1, cfg1 := e.enrolled(t, "edge-1")
	id2, _ := e.enrolled(t, "edge-2")
	ag := e.online(id1, CapTunnel)
	e.online(id2, CapTunnel)

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		(&tunnel.Agent{URL: e.url, TLS: cfg1, Auth: &tunnel.Authorizer{Self: id2}}).Run(ctx)
	}()
	defer func() {
		cancel()
		wg.Wait()
	}()
	waitTunnel(t, func() bool { return e.svc.TunnelStatus(id1).Connections == tunnel.PoolSize })
	if n := e.svc.TunnelStatus(id2).Connections; n != 0 {
		t.Fatalf("edge-1's certificate opened %d tunnel connections for edge-2", n)
	}

	close(ag.done)
	waitTunnel(t, func() bool { return e.svc.TunnelStatus(id1).Connections == 0 })
}

func TestDialContainerNeedsCapability(t *testing.T) {
	e := newTunnelEnv(t)
	id, _ := e.enrolled(t, "edge-1")
	e.online(id)
	if _, err := e.svc.DialContainer(context.Background(), id, "web", 80); !errors.Is(err, ErrTunnelUnsupported) {
		t.Fatalf("err = %v, want %v", err, ErrTunnelUnsupported)
	}
	if _, err := e.svc.DialContainer(context.Background(), "nope", "web", 80); !errors.Is(err, ErrAgentGone) {
		t.Fatalf("offline host: err = %v, want %v", err, ErrAgentGone)
	}
}

func waitTunnel(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
