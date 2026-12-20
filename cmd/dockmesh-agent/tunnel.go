package main

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"encoding/base64"
	"log/slog"
	"net/url"
	"slices"
	"strings"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/tunnel"
	"github.com/moby/moby/client"
)

// startTunnel runs the tunnel pool for the lifetime of the control session
// when the server offers it; the route key is only valid for that session.
func startTunnel(ctx context.Context, dialURL string, tlsCfg *tls.Config, welcome agents.WelcomePayload, cli *client.Client) {
	if !slices.Contains(welcome.Capabilities, agents.CapTunnel) {
		return
	}
	key, err := base64.StdEncoding.DecodeString(welcome.TunnelKey)
	if err != nil || len(key) != ed25519.PublicKeySize {
		slog.Warn("tunnel off: the server sent no valid route key")
		return
	}
	u, err := tunnelURL(dialURL)
	if err != nil {
		slog.Warn("tunnel off", "err", err)
		return
	}
	a := &tunnel.Agent{
		URL: u,
		TLS: tlsCfg,
		Auth: &tunnel.Authorizer{
			ServerKey: ed25519.PublicKey(key),
			Self:      welcome.AgentID,
			Resolver:  tunnel.DockerResolver{Client: cli},
			Swarm:     tunnel.DockerResolver{Client: cli},
		},
	}
	slog.Info("tunnel on", "congestion", tunnel.Congestion())
	go a.Run(ctx)
}

// tunnelURL swaps the control session's /connect for the tunnel path and
// keeps any prefix in front of it.
func tunnelURL(dialURL string) (string, error) {
	u, err := url.Parse(dialURL)
	if err != nil {
		return "", err
	}
	u.Path = strings.TrimSuffix(strings.TrimSuffix(u.Path, "/"), "/connect") + agents.TunnelPath
	u.RawPath = ""
	return u.String(), nil
}
