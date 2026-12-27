package proxy

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/client"
)

// SettingsStore is the part of the settings store the boot decision needs.
type SettingsStore interface {
	Get(key, def string) string
	Set(ctx context.Context, key, value string) error
	SetAll(ctx context.Context, values map[string]string) error
}

// KeyEnabled is the settings key holding the operator's proxy on/off choice.
const KeyEnabled = "proxy_enabled"

// Reconcile brings the proxy into the state the operator chose before the
// restart: when it should run, EnableProxy keeps or recreates the Caddy
// container and pushes the stored routes. envDefault is the fallback when
// the setting was never saved.
func (s *Service) Reconcile(ctx context.Context, st SettingsStore, envDefault bool) (bool, error) {
	s.detectTCPAdmin(ctx)
	if !s.wanted(ctx, st, envDefault) {
		return false, nil
	}
	return true, s.EnableProxy(ctx)
}

// wanted reads the operator's choice. When the setting is unset but a
// managed container exists that carries routes or has routes waiting in
// the database, the proxy was in use: it is treated as enabled and that
// choice is saved.
func (s *Service) wanted(ctx context.Context, st SettingsStore, envDefault bool) bool {
	if raw := st.Get(KeyEnabled, ""); raw != "" {
		return raw == "true" || raw == "1" || raw == "yes"
	}
	if envDefault {
		return true
	}
	if !s.inUse(ctx) {
		return false
	}
	if err := st.Set(ctx, KeyEnabled, "true"); err != nil {
		slog.Warn("proxy: saving adopted proxy_enabled failed", "err", err)
	} else {
		slog.Info("proxy: managed container found with routes, treating the proxy as enabled")
	}
	return true
}

// detectTCPAdmin points Dockmesh at the TCP admin API while the container
// from an older version still has it, so the boot decision can ask it.
func (s *Service) detectTCPAdmin(ctx context.Context) {
	if s.docker == nil {
		return
	}
	res, err := s.docker.Raw().ContainerInspect(ctx, ProxyContainerName, client.ContainerInspectOptions{})
	if err == nil && s.isOldManagedContainer(ctx, &res.Container) {
		s.useLegacyAdmin()
	}
}

func (s *Service) state(ctx context.Context) (exists, running bool) {
	if s.containerState != nil {
		return s.containerState(ctx)
	}
	if s.docker == nil {
		return false, false
	}
	res, err := s.docker.Raw().ContainerInspect(ctx, ProxyContainerName, client.ContainerInspectOptions{})
	if err != nil {
		if !cerrdefs.IsNotFound(err) {
			slog.Warn("proxy: container inspect failed", "err", err)
		}
		return false, false
	}
	return true, res.Container.State != nil && res.Container.State.Running
}

func (s *Service) inUse(ctx context.Context) bool {
	exists, _ := s.state(ctx)
	if !exists {
		return false
	}
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM proxy_routes WHERE enabled = 1`).Scan(&n); err == nil && n > 0 {
		return true
	}
	return caddyHasRoutes(ctx)
}

func caddyHasRoutes(ctx context.Context) bool {
	resp, err := adminDo(ctx, http.MethodGet, "/config/apps/http/servers", nil, 2*time.Second)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return false
	}
	var servers map[string]struct {
		Routes []json.RawMessage `json:"routes"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&servers); err != nil {
		return false
	}
	for _, sv := range servers {
		if len(sv.Routes) > 0 {
			return true
		}
	}
	return false
}
