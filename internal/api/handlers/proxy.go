package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/clusters"
	"github.com/dockmesh/dockmesh/internal/operations"
	"github.com/dockmesh/dockmesh/internal/proxy"
	"github.com/dockmesh/dockmesh/internal/proxyimage"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/go-chi/chi/v5"
)

type proxyRouteRequest struct {
	Host     string `json:"host"`
	Upstream string `json:"upstream"`
	TLSMode  string `json:"tls_mode"`
	// Enabled is *bool so PUT bodies that omit the field keep the
	// existing state.
	Enabled *bool `json:"enabled,omitempty"`
	// Options stay raw so an omitted object (keep on update) can be
	// told apart from an empty one (defaults).
	Options json.RawMessage `json:"options,omitempty"`
	Paths   json.RawMessage `json:"paths,omitempty"`
}

// maxProxyRouteBody bounds route create/update bodies; options are small.
const maxProxyRouteBody = 256 << 10

// writeProxyRouteError maps validation errors of route writes to 4xx.
// It reports false when err is not one of them.
func writeProxyRouteError(w http.ResponseWriter, err error) bool {
	switch {
	case errors.Is(err, proxy.ErrDuplicateHost):
		writeError(w, http.StatusConflict, "host already has a route")
	case errors.Is(err, proxy.ErrWWWConflict):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, proxy.ErrRouteNotFound):
		writeError(w, http.StatusNotFound, "route not found")
	case errors.Is(err, proxy.ErrInvalidTLSMode):
		writeError(w, http.StatusBadRequest, "invalid tls_mode")
	case errors.Is(err, proxy.ErrApplyRejected):
		writeError(w, http.StatusInternalServerError, proxy.ErrApplyRejected.Error())
	case errors.Is(err, proxy.ErrInvalidUpstream), errors.Is(err, proxy.ErrAdminUpstream),
		errors.Is(err, proxy.ErrInvalidHost), errors.Is(err, proxy.ErrInvalidOptions):
		writeError(w, http.StatusBadRequest, err.Error())
	default:
		return false
	}
	return true
}

// orNone keeps an empty change list as [] in audit details.
func orNone(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

// canEditProxy reports whether the caller may see header values and the
// full forward-auth URL; viewers get them masked.
func canEditProxy(r *http.Request) bool {
	return middleware.Allowed(r.Context(), rbac.PermProxyUpdate)
}

// persistProxyEnabled stores the operator's choice so it is applied again
// after a restart. A failed write is logged: the container is already in
// the requested state and the toggle can be repeated.
func (h *Handlers) persistProxyEnabled(r *http.Request, value string) {
	if h.Settings == nil {
		return
	}
	if err := h.Settings.Set(r.Context(), proxy.KeyEnabled, value); err != nil {
		slog.Error("proxy: saving proxy_enabled failed", "err", err)
	}
}

func (h *Handlers) ProxyStatus(w http.ResponseWriter, r *http.Request) {
	if h.Proxy == nil {
		writeError(w, http.StatusServiceUnavailable, "proxy not configured")
		return
	}
	writeJSON(w, http.StatusOK, h.Proxy.GetStatus(r.Context()))
}

func (h *Handlers) ProxyEnable(w http.ResponseWriter, r *http.Request) {
	if h.Proxy == nil {
		writeError(w, http.StatusServiceUnavailable, "proxy not configured")
		return
	}
	if err := h.Proxy.EnableProxy(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	h.persistProxyEnabled(r, "true")
	h.audit(r, "proxy.enable", "", nil)
	writeJSON(w, http.StatusOK, h.Proxy.GetStatus(r.Context()))
}

func (h *Handlers) ProxyDisable(w http.ResponseWriter, r *http.Request) {
	if h.Proxy == nil {
		writeError(w, http.StatusServiceUnavailable, "proxy not configured")
		return
	}
	if err := h.Proxy.DisableProxy(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	h.persistProxyEnabled(r, "false")
	h.audit(r, "proxy.disable", "", nil)
	w.WriteHeader(http.StatusNoContent)
}

// GetProxyMetrics scrapes Caddy's Prometheus /metrics endpoint and
// returns a per-host snapshot for the proxy dashboard. Returns an
// empty snapshot rather than 503 when Caddy doesn't expose metrics —
// the UI still renders the route list and just hides the charts.
func (h *Handlers) GetProxyMetrics(w http.ResponseWriter, r *http.Request) {
	if h.Proxy == nil {
		writeError(w, http.StatusServiceUnavailable, "proxy not configured")
		return
	}
	snap, err := h.Proxy.Metrics(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, snap)
}

// ListACMEEvents returns the recent ACME issuance / renewal events the
// log tailer has captured. Empty array when the proxy is disabled or
// no events have happened yet.
func (h *Handlers) ListACMEEvents(w http.ResponseWriter, r *http.Request) {
	if h.Proxy == nil {
		writeJSON(w, http.StatusOK, []proxy.ACMEEvent{})
		return
	}
	writeJSON(w, http.StatusOK, h.Proxy.ACMEEvents())
}

func (h *Handlers) ListProxyRoutes(w http.ResponseWriter, r *http.Request) {
	if h.Proxy == nil {
		writeError(w, http.StatusServiceUnavailable, "proxy not configured")
		return
	}
	routes, err := h.Proxy.ListRoutes(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Probe each route's TLS to surface cert metadata (issuer +
	// validity window) so the UI can render expiry warnings. Bounded
	// to 6 seconds total — Caddy's local rate-limiting tolerates ~12
	// concurrent probes; we don't want a slow lookup to stall the
	// list response.
	ctx, cancel := context.WithTimeout(r.Context(), 6*time.Second)
	defer cancel()
	routes = h.Proxy.EnrichWithCertInfo(ctx, routes)
	if !canEditProxy(r) {
		for i := range routes {
			routes[i].Mask()
		}
	}
	writeJSON(w, http.StatusOK, routes)
}

func (h *Handlers) CreateProxyRoute(w http.ResponseWriter, r *http.Request) {
	if h.Proxy == nil {
		writeError(w, http.StatusServiceUnavailable, "proxy not configured")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxProxyRouteBody)
	var req proxyRouteRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	if req.Host == "" || req.Upstream == "" {
		writeError(w, http.StatusBadRequest, "host and upstream required")
		return
	}
	if req.TLSMode == "" {
		req.TLSMode = "auto"
	}
	opts, err := proxy.ParseOptions(req.Options)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	paths, err := proxy.ParsePaths(req.Paths)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !h.requireProxyTarget(w, r, req.Upstream) {
		return
	}
	spec := proxy.RouteSpec{Host: req.Host, Upstream: req.Upstream, TLSMode: req.TLSMode, Options: opts}
	if paths != nil {
		spec.Paths = *paths
	}
	started := time.Now()
	op := h.Operations.Start(r.Context(), operations.Spec{
		Kind:   opProxySite,
		Target: req.Host,
		Ref:    "proxy-site:" + req.Host,
		Actor:  opActor(r.Context()),
		Steps:  proxy.NewSiteSteps,
	})
	route, err := h.Proxy.CreateRoute(operations.WithOp(r.Context(), op), spec)
	if err != nil {
		op.Finish(err)
	} else {
		go h.Proxy.WatchCertificate(context.WithoutCancel(r.Context()), op, route.Host, route.TLSMode, started)
	}
	if writeProxyRouteError(w, err) {
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	details := map[string]any{"upstream": req.Upstream, "tls_mode": req.TLSMode}
	if opts != nil {
		details["options"] = orNone(proxy.ChangedGroups(proxy.SiteOptions{}, *opts))
	}
	if len(route.Paths) > 0 {
		details["paths"] = len(route.Paths)
	}
	h.audit(r, "proxy.route_create", req.Host, details)
	if route.SkipsVerify() {
		h.audit(r, "proxy.route_tls_unverified", route.Host, nil)
	}
	writeJSON(w, http.StatusCreated, route)
}

func (h *Handlers) UpdateProxyRoute(w http.ResponseWriter, r *http.Request) {
	if h.Proxy == nil {
		writeError(w, http.StatusServiceUnavailable, "proxy not configured")
		return
	}
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxProxyRouteBody)
	var req proxyRouteRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	opts, err := proxy.ParseOptions(req.Options)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	paths, err := proxy.ParsePaths(req.Paths)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !h.requireRouteTarget(w, r, id) || !h.requireProxyTarget(w, r, req.Upstream) {
		return
	}
	changed, err := h.Proxy.UpdateRoute(r.Context(), id, req.Upstream, req.TLSMode, req.Enabled, opts, paths)
	if writeProxyRouteError(w, err) {
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	details := map[string]any{"changed": orNone(changed)}
	if slices.Contains(changed, "upstream") {
		details["upstream"] = req.Upstream
	}
	h.audit(r, "proxy.route_update", idStr, details)
	route, err := h.Proxy.GetRoute(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if route.SkipsVerify() && len(changed) > 0 {
		h.audit(r, "proxy.route_tls_unverified", route.Host, nil)
	}
	writeJSON(w, http.StatusOK, route)
}

// SetProxyRouteEnabled flips just the enabled flag for one route. Used
// by the row-level toggle in the routes table — saves the caller from
// having to send back upstream + tls_mode unchanged just to disable a
// host. Body: `{"enabled": true|false}`.
//
//	PATCH /api/v1/proxy/routes/{id}/enabled
func (h *Handlers) SetProxyRouteEnabled(w http.ResponseWriter, r *http.Request) {
	if h.Proxy == nil {
		writeError(w, http.StatusServiceUnavailable, "proxy not configured")
		return
	}
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}
	var body struct {
		Enabled bool `json:"enabled"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	if !h.requireRouteTarget(w, r, id) {
		return
	}
	err = h.Proxy.SetRouteEnabled(r.Context(), id, body.Enabled)
	if writeProxyRouteError(w, err) {
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	state := "enabled"
	if !body.Enabled {
		state = "disabled"
	}
	h.audit(r, "proxy.route_"+state, idStr, nil)
	w.WriteHeader(http.StatusNoContent)
}

// GetProxyRouteMetrics returns the per-host slice of the current Caddy
// metrics snapshot for one route. Cheaper than fetching the full
// MetricsSnapshot when only one row needs to be refreshed (e.g. the
// expanded-route panel polls this every 5s).
//
//	GET /api/v1/proxy/routes/{id}/metrics
func (h *Handlers) GetProxyRouteMetrics(w http.ResponseWriter, r *http.Request) {
	if h.Proxy == nil {
		writeError(w, http.StatusServiceUnavailable, "proxy not configured")
		return
	}
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}
	routes, err := h.Proxy.ListRoutes(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	var host string
	for _, rt := range routes {
		if rt.ID == id {
			host = rt.Host
			break
		}
	}
	if host == "" {
		writeError(w, http.StatusNotFound, "route not found")
		return
	}
	snap, err := h.Proxy.Metrics(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	for _, hm := range snap.PerHost {
		if hm.Host == host {
			writeJSON(w, http.StatusOK, hm)
			return
		}
	}
	// No metrics for this host yet — return an empty zero-value slice so
	// the caller renders "0 req/s" instead of a 404.
	writeJSON(w, http.StatusOK, map[string]any{
		"host":                host,
		"requests":            0,
		"requests_per_second": 0,
		"status_buckets":      map[string]uint64{},
		"p95_latency_ms":      0,
	})
}

// GetProxyRouteConfig returns the Caddy config Dockmesh generates for
// one site, read-only and with basic-auth hashes redacted.
//
//	GET /api/v1/proxy/routes/{id}/config
func (h *Handlers) GetProxyRouteConfig(w http.ResponseWriter, r *http.Request) {
	if h.Proxy == nil {
		writeError(w, http.StatusServiceUnavailable, "proxy not configured")
		return
	}
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}
	preview, err := h.Proxy.SiteConfig(r.Context(), id, !canEditProxy(r))
	if errors.Is(err, proxy.ErrRouteNotFound) {
		writeError(w, http.StatusNotFound, "route not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, preview)
}

func (h *Handlers) DeleteProxyRoute(w http.ResponseWriter, r *http.Request) {
	if h.Proxy == nil {
		writeError(w, http.StatusServiceUnavailable, "proxy not configured")
		return
	}
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}
	if !h.requireRouteTarget(w, r, id) {
		return
	}
	if err := h.Proxy.DeleteRoute(r.Context(), id); err != nil {
		if !writeProxyRouteError(w, err) {
			writeError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	h.audit(r, "proxy.route_delete", idStr, nil)
	w.WriteHeader(http.StatusNoContent)
}

// ImportProxyCaddyfile maps the sites of a Caddyfile to routes with
// options. Importable sites are created disabled unless dry_run is set;
// what can't be mapped is reported per site.
//
//	POST /api/v1/proxy/import
func (h *Handlers) ImportProxyCaddyfile(w http.ResponseWriter, r *http.Request) {
	if h.Proxy == nil {
		writeError(w, http.StatusServiceUnavailable, "proxy not configured")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 2*proxy.MaxCaddyfileSize)
	var req struct {
		Caddyfile string `json:"caddyfile"`
		DryRun    bool   `json:"dry_run"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	if strings.TrimSpace(req.Caddyfile) == "" {
		writeError(w, http.StatusBadRequest, "caddyfile required")
		return
	}
	res, err := h.Proxy.ImportCaddyfile(r.Context(), req.Caddyfile, req.DryRun)
	switch {
	case errors.Is(err, proxy.ErrProxyNotConfigured):
		writeError(w, http.StatusConflict, "start the proxy first: Caddy reads the Caddyfile")
		return
	case errors.Is(err, proxy.ErrCaddyfileRejected), errors.Is(err, proxy.ErrCaddyfileInvalid):
		writeError(w, http.StatusBadRequest, err.Error())
		return
	case err != nil:
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	var created []string
	for _, s := range res.Sites {
		if s.RouteID != 0 {
			created = append(created, s.Host)
		}
	}
	h.audit(r, "proxy.import", "", map[string]any{"dry_run": req.DryRun, "created": created, "sites": len(res.Sites)})
	writeJSON(w, http.StatusOK, res)
}

// GetProxyVersion reports the running Caddy version and the tested
// versions this release can switch to.
//
//	GET /api/v1/proxy/version
func (h *Handlers) GetProxyVersion(w http.ResponseWriter, r *http.Request) {
	if h.Proxy == nil {
		writeError(w, http.StatusServiceUnavailable, "proxy not configured")
		return
	}
	info := h.Proxy.VersionInfo()
	// A custom image can name a private registry.
	if !info.Managed && !canEditProxy(r) {
		info.Image = ""
		info.CustomImage = ""
	}
	writeJSON(w, http.StatusOK, info)
}

// SetProxyVersion switches Caddy to another tested version; the switch
// is undone when the new container doesn't take the config.
//
//	PUT /api/v1/proxy/version
func (h *Handlers) SetProxyVersion(w http.ResponseWriter, r *http.Request) {
	if h.Proxy == nil {
		writeError(w, http.StatusServiceUnavailable, "proxy not configured")
		return
	}
	var req struct {
		Version string `json:"version"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	// A version chosen by hand would be replaced by the next image update,
	// so updates are pinned first and unpinned again if the switch fails.
	var before proxyimage.Mode
	if h.ProxyImages != nil {
		if before = h.ProxyImages.Mode(); before != proxyimage.ModePinned {
			if err := h.ProxyImages.SetMode(r.Context(), proxyimage.ModePinned); err != nil {
				writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
		}
	}
	ch, err := h.Proxy.SwitchVersion(r.Context(), req.Version)
	if h.ProxyImages != nil && before != proxyimage.ModePinned {
		if err != nil || ch.From == ch.To {
			if rerr := h.ProxyImages.SetMode(context.WithoutCancel(r.Context()), before); rerr != nil {
				slog.Warn("proxy: restoring the image update mode failed", "err", rerr)
			}
		} else {
			h.auditDetached(r, "proxy.settings_update", "", map[string]any{"before": map[string]string{"image_updates": string(before)}, "after": map[string]string{"image_updates": string(proxyimage.ModePinned)}})
		}
	}
	h.writeVersionSwitch(w, r, "proxy.version_update", ch, err)
}

// RollbackProxyVersion switches back to the version before the last
// switch.
//
//	POST /api/v1/proxy/version/rollback
func (h *Handlers) RollbackProxyVersion(w http.ResponseWriter, r *http.Request) {
	if h.Proxy == nil {
		writeError(w, http.StatusServiceUnavailable, "proxy not configured")
		return
	}
	left, _ := h.Proxy.CurrentImage()
	ch, err := h.Proxy.RollbackVersion(r.Context())
	// An image an update installed isn't installed again once rolled back.
	if err == nil && h.ProxyImages != nil && proxy.ValidChannelImage(left) {
		if now, _ := h.Proxy.CurrentImage(); now != left {
			h.ProxyImages.Skip(context.WithoutCancel(r.Context()), left, "rolled back by hand")
		}
	}
	h.writeVersionSwitch(w, r, "proxy.version_rollback", ch, err)
}

// writeVersionSwitch audits detached from the request, which may have
// been cancelled while the container was replaced.
func (h *Handlers) writeVersionSwitch(w http.ResponseWriter, r *http.Request, action string, ch proxy.VersionChange, err error) {
	switch {
	case errors.Is(err, proxy.ErrVersionReadOnly), errors.Is(err, proxy.ErrProxyNotRunning), errors.Is(err, proxy.ErrDNSNeedsImage):
		writeError(w, http.StatusConflict, err.Error())
		return
	case errors.Is(err, proxy.ErrUnknownVersion), errors.Is(err, proxy.ErrNoPreviousVersion):
		writeError(w, http.StatusBadRequest, err.Error())
		return
	case errors.Is(err, proxy.ErrVersionSwitchFailed):
		result := "rolled back"
		if errors.Is(err, proxy.ErrVersionRollbackFailed) {
			result = "rollback failed"
		}
		h.auditDetached(r, action, ch.To, map[string]string{"from": ch.From, "to": ch.To, "result": result, "error": err.Error()})
		writeError(w, http.StatusBadGateway, err.Error())
		return
	case err != nil:
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if ch.From != ch.To {
		h.auditDetached(r, action, ch.To, map[string]string{"from": ch.From, "to": ch.To})
	}
	writeJSON(w, http.StatusOK, ch.Info)
}

// GetProxySettings returns the proxy-wide options. Without proxy.update
// the ACME email is shown with its local part hidden.
//
//	GET /api/v1/proxy/settings
func (h *Handlers) GetProxySettings(w http.ResponseWriter, r *http.Request) {
	if h.Proxy == nil {
		writeError(w, http.StatusServiceUnavailable, "proxy not configured")
		return
	}
	st := h.Proxy.ProxySettings()
	if !canEditProxy(r) {
		st = st.Masked()
	}
	writeJSON(w, http.StatusOK, st)
}

// UpdateProxySettings stores and applies the proxy-wide options.
//
//	PUT /api/v1/proxy/settings
func (h *Handlers) UpdateProxySettings(w http.ResponseWriter, r *http.Request) {
	if h.Proxy == nil {
		writeError(w, http.StatusServiceUnavailable, "proxy not configured")
		return
	}
	var req proxy.Settings
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	before := h.Proxy.ProxySettings()
	err := h.Proxy.SaveSettings(r.Context(), req)
	if errors.Is(err, proxy.ErrInvalidSettings) {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	after := h.Proxy.ProxySettings()
	h.auditDetached(r, "proxy.settings_update", "", map[string]any{"before": before, "after": after})
	writeJSON(w, http.StatusOK, after)
}

// requireProxyTarget checks a container or Swarm upstream before it is
// saved: the host must be an agent host and the caller must see that
// container, or the caller must see the Swarm service. Other upstreams
// pass. Writes the error and returns false otherwise.
func (h *Handlers) requireProxyTarget(w http.ResponseWriter, r *http.Request, upstream string) bool {
	if proxy.IsSwarmUpstream(upstream) {
		t, err := proxy.ParseSwarmUpstream(upstream)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return false
		}
		return h.requireSwarmTarget(w, r, t, true)
	}
	if !proxy.IsContainerUpstream(upstream) {
		return true
	}
	t, err := proxy.ParseContainerUpstream(upstream)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return false
	}
	if h.Agents == nil {
		writeError(w, http.StatusBadRequest, "container targets need agent hosts")
		return false
	}
	if _, err := h.Agents.Get(r.Context(), t.HostID); err != nil {
		if errors.Is(err, agents.ErrNotFound) {
			writeError(w, http.StatusBadRequest, "unknown host "+t.HostID)
		} else {
			writeError(w, http.StatusInternalServerError, err.Error())
		}
		return false
	}
	return h.requireContainerScope(w, r, rbac.PermContainersView, t.HostID, t.Container)
}

// requireRouteTarget checks the stored upstream of route id like
// requireProxyTarget, so a caller who can't see a route's container or
// service can't change or remove the route either. A missing route
// passes; the action reports it.
func (h *Handlers) requireRouteTarget(w http.ResponseWriter, r *http.Request, id int64) bool {
	cur, err := h.Proxy.GetRoute(r.Context(), id)
	if errors.Is(err, proxy.ErrRouteNotFound) {
		return true
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return false
	}
	if cur.Swarm != nil {
		return h.requireSwarmTarget(w, r, *cur.Swarm, false)
	}
	if cur.Target == nil {
		return true
	}
	return h.requireContainerScope(w, r, rbac.PermContainersView, cur.Target.HostID, cur.Target.Container)
}

// swarmServiceRes is the resource a caller must see a Swarm service
// through: its stack with stacks.view, or the cluster with
// containers.view for a service no stack owns.
func swarmServiceRes(cluster string, svc agents.SwarmService) (rbac.Resource, rbac.Perm) {
	if svc.Stack != "" {
		return rbac.Resource{ClusterID: cluster, StackName: svc.Stack}, rbac.PermStacksView
	}
	return rbac.Resource{ClusterID: cluster}, rbac.PermContainersView
}

// seesSwarmOf reports whether the caller may see some service of cluster:
// containers.view on the cluster, or stacks.view on it or on one of its
// stacks. Callers who can't are answered before the cluster is read, so
// they learn nothing about its services or managers.
func (h *Handlers) seesSwarmOf(r *http.Request, cluster string) bool {
	res := rbac.Resource{ClusterID: cluster}
	return h.allowedOn(r, res, rbac.PermContainersView) || h.allowedOn(r, res, rbac.PermStacksView) ||
		middleware.AccessOf(r.Context()).AllowsNear(rbac.PermStacksView, cluster, nil)
}

// requireSwarmTarget checks that the caller sees t's service. A new target
// must name a service that exists. For a stored one whose service can't be
// read (removed, or the cluster unreachable) the stack is unknown, so the
// caller needs containers.view on the whole cluster. Only that permission
// learns why a lookup failed; others get the same 403 as for a service
// they can't see.
func (h *Handlers) requireSwarmTarget(w http.ResponseWriter, r *http.Request, t proxy.SwarmTarget, mustExist bool) bool {
	if h.Clusters == nil || h.Hosts == nil && h.SwarmOps == nil {
		writeError(w, http.StatusBadRequest, "Swarm targets need clusters")
		return false
	}
	clusterRes := rbac.Resource{ClusterID: t.Cluster}
	if !h.seesSwarmOf(r, t.Cluster) {
		h.writeScopeDenied(w, r, rbac.PermContainersView, clusterRes, "service "+t.Service)
		return false
	}
	svc, err := h.swarmTargetService(r.Context(), t)
	if err != nil && mustExist && !h.allowedOn(r, clusterRes, rbac.PermContainersView) {
		h.writeScopeDenied(w, r, rbac.PermContainersView, clusterRes, "service "+t.Service)
		return false
	}
	if err != nil && mustExist {
		switch {
		case errors.Is(err, clusters.ErrNotFound):
			writeError(w, http.StatusBadRequest, "unknown cluster "+t.Cluster)
		case errors.Is(err, agents.ErrSwarmServiceNotFound):
			writeError(w, http.StatusBadRequest, "service "+t.Service+" not found in the cluster")
		default:
			writeClusterReadError(w, err)
		}
		return false
	}
	res, perm := rbac.Resource{ClusterID: t.Cluster}, rbac.PermContainersView
	if err == nil {
		res, perm = swarmServiceRes(t.Cluster, svc)
	}
	if !h.allowedOn(r, res, perm) {
		h.writeScopeDenied(w, r, perm, res, "service "+t.Service)
		return false
	}
	return true
}

// swarmTargetService finds t's service by its exact name in the cluster's
// service list.
func (h *Handlers) swarmTargetService(ctx context.Context, t proxy.SwarmTarget) (agents.SwarmService, error) {
	if _, err := h.Clusters.Get(ctx, t.Cluster); err != nil {
		return agents.SwarmService{}, err
	}
	hostID, err := h.Clusters.ReadHost(ctx, t.Cluster)
	if err != nil {
		return agents.SwarmService{}, err
	}
	list, err := h.swarm().SwarmServices(ctx, hostID)
	if err != nil {
		return agents.SwarmService{}, err
	}
	for _, s := range list.Services {
		if s.Name == t.Service {
			return s, nil
		}
	}
	return agents.SwarmService{}, agents.ErrSwarmServiceNotFound
}

// proxySwarmService is a service a site can point at.
type proxySwarmService struct {
	Name         string `json:"name"`
	Stack        string `json:"stack,omitempty"`
	Mode         string `json:"mode"`
	RunningTasks uint64 `json:"running_tasks"`
	DesiredTasks uint64 `json:"desired_tasks"`
	// Ports are the service's TCP target ports, for the port field.
	Ports []uint32 `json:"ports"`
}

// ListProxySwarmServices lists the services of a cluster the caller may
// point a site at: services of stacks they see with stacks.view, and
// services without a stack when they hold containers.view on the cluster.
//
//	GET /api/v1/proxy/clusters/{id}/services
func (h *Handlers) ListProxySwarmServices(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if !h.seesSwarmOf(r, id) {
		h.writeScopeDenied(w, r, rbac.PermContainersView, rbac.Resource{ClusterID: id}, "cluster "+id)
		return
	}
	// A stack scope without a host reaches every cluster; such callers
	// get no detail on why a cluster can't be read.
	res := rbac.Resource{ClusterID: id}
	detail := h.allowedOn(r, res, rbac.PermContainersView) || h.allowedOn(r, res, rbac.PermStacksView)
	readFailed := func(err error) {
		if detail {
			writeClusterReadError(w, err)
			return
		}
		h.writeScopeDenied(w, r, rbac.PermContainersView, res, "cluster "+id)
	}
	if _, err := h.Clusters.Get(r.Context(), id); err != nil {
		readFailed(err)
		return
	}
	hostID, err := h.Clusters.ReadHost(r.Context(), id)
	if err != nil {
		readFailed(err)
		return
	}
	list, err := h.swarm().SwarmServices(r.Context(), hostID)
	if err != nil {
		readFailed(err)
		return
	}
	out := []proxySwarmService{}
	for _, s := range list.Services {
		if res, perm := swarmServiceRes(id, s); !h.allowedOn(r, res, perm) {
			continue
		}
		ps := proxySwarmService{Name: s.Name, Stack: s.Stack, Mode: s.Mode, RunningTasks: s.RunningTasks,
			DesiredTasks: s.DesiredTasks, Ports: []uint32{}}
		for _, p := range s.Ports {
			if (p.Protocol == "" || p.Protocol == "tcp") && !slices.Contains(ps.Ports, p.TargetPort) {
				ps.Ports = append(ps.Ports, p.TargetPort)
			}
		}
		out = append(out, ps)
	}
	slices.SortFunc(out, func(a, b proxySwarmService) int { return strings.Compare(a.Name, b.Name) })
	writeJSON(w, http.StatusOK, map[string]any{"services": out})
}
