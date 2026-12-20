package agents

import (
	"context"
	"encoding/base64"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/dockmesh/dockmesh/internal/i18n"
	"github.com/dockmesh/dockmesh/internal/notices"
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

// ErrTunnelNoSwarm is returned for a host whose agent can't dial Swarm
// tasks.
var ErrTunnelNoSwarm = errors.New("the agent on this host is too old for Swarm routes; update it")

// DialSwarm opens a stream to port of one of t's tasks through agent id,
// which runs on t.Node. The agent checks the tasks on its own.
func (s *Service) DialSwarm(ctx context.Context, id string, t tunnel.SwarmTarget, port int) (net.Conn, error) {
	if s.tunnel == nil {
		return nil, tunnel.ErrNoSession
	}
	if err := s.SwarmTunnelReady(id); err != nil {
		return nil, err
	}
	return s.tunnel.DialSwarm(ctx, id, t, port)
}

// SwarmTunnelReady says why agent id can't carry Swarm routes, or nil.
func (s *Service) SwarmTunnelReady(id string) error {
	ag := s.GetConnected(id)
	if ag == nil {
		return ErrAgentGone
	}
	if !ag.Hello.Has(CapTunnel) || !ag.Hello.Has(CapTunnelSwarm) {
		return ErrTunnelNoSwarm
	}
	return nil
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

const tunnelBBRNoticePrefix = "agents.tunnel-no-bbr."

// TunnelNotices tells admins about every host in `used` whose tunnel runs
// without BBR, and resolves the notice of every other connected host.
func (s *Service) TunnelNotices(ctx context.Context, used map[string]bool) {
	if s.notices == nil || s.tunnel == nil {
		return
	}
	for _, id := range s.Connected() {
		ag := s.GetConnected(id)
		if ag == nil {
			continue
		}
		st := s.tunnel.Status(id)
		active := used[id] && st.Connections > 0 && st.Congestion != "bbr"
		if err := s.notices.Set(ctx, active, notices.RaiseInput{
			Key:      tunnelBBRNoticePrefix + id,
			Audience: notices.Admins(),
			Severity: notices.SevInfo,
			Title:    i18n.Msg("notice.tunnel_no_bbr.title", ag.Name),
			Body:     i18n.Msg("notice.tunnel_no_bbr.body", ag.Name, st.Congestion),
			Link:     "/hosts/" + id,
		}); err != nil {
			slog.Warn("tunnel notice", "agent", ag.Name, "err", err)
		}
	}
}

// StartTunnelNotices re-checks the tunnel notices every interval until ctx
// ends; used returns the hosts container sites point at.
func (s *Service) StartTunnelNotices(ctx context.Context, interval time.Duration, used func() map[string]bool) {
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s.TunnelNotices(ctx, used())
			}
		}
	}()
}
