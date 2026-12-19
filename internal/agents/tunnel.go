package agents

import (
	"context"
	"encoding/base64"
	"errors"
	"log/slog"
	"net"
	"net/http"

	"github.com/dockmesh/dockmesh/internal/pki"
	"github.com/dockmesh/dockmesh/internal/tunnel"
)

// TunnelPath is where agents open their tunnel connections.
const TunnelPath = tunnel.Path

// SetTunnel turns the tunnel on for agents that support it.
func (s *Service) SetTunnel(t *tunnel.Server) { s.tunnel = t }

func (s *Service) tunnelKey() string {
	if s.tunnel == nil {
		return ""
	}
	return base64.StdEncoding.EncodeToString(s.tunnel.PublicKey())
}

// ErrTunnelUnsupported is returned for a host whose agent can't carry
// tunnel streams.
var ErrTunnelUnsupported = errors.New("the agent on this host is too old for container routes; update it")

// DialContainer opens a stream to port of container on agent id through the
// tunnel. The agent decides on its own whether the target is allowed.
func (s *Service) DialContainer(ctx context.Context, id, container string, port int) (net.Conn, error) {
	if s.tunnel == nil {
		return nil, tunnel.ErrNoSession
	}
	ag := s.GetConnected(id)
	if ag == nil {
		return nil, ErrAgentGone
	}
	if !ag.Hello.Has(CapTunnel) {
		return nil, ErrTunnelUnsupported
	}
	return s.tunnel.Dial(ctx, id, container, port)
}

// TunnelStatus returns the tunnel pool of agent id.
func (s *Service) TunnelStatus(id string) tunnel.Status {
	if s.tunnel == nil {
		return tunnel.Status{}
	}
	return s.tunnel.Status(id)
}

// TunnelHandler accepts tunnel connections. The agent is identified by the
// verified client certificate alone, and only while it has a control
// session that advertised the tunnel; that session's end closes the
// tunnel connections too.
func TunnelHandler(svc *Service) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if svc.tunnel == nil {
			http.NotFound(w, r)
			return
		}
		if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 || len(r.TLS.VerifiedChains) == 0 {
			http.Error(w, "client certificate required", http.StatusUnauthorized)
			return
		}
		fp := pki.FingerprintFromCert(r.TLS.PeerCertificates[0])
		agent, err := svc.LookupByFingerprint(r.Context(), fp)
		if errors.Is(err, ErrNotFound) {
			http.Error(w, "agent not registered", http.StatusUnauthorized)
			return
		}
		if err != nil {
			slog.Warn("tunnel connect: lookup", "err", err)
			http.Error(w, "try again later", http.StatusServiceUnavailable)
			return
		}
		if agent.Status == "revoked" {
			http.Error(w, "agent revoked", http.StatusForbidden)
			return
		}
		ag := svc.GetConnected(agent.ID)
		if ag == nil || ag.removed.Load() || !ag.Hello.Has(CapTunnel) {
			http.Error(w, "no control session", http.StatusConflict)
			return
		}
		svc.tunnel.Serve(w, r, agent.ID, ag.done)
	})
}
