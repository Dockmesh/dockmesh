package handlers

import (
	"errors"
	"maps"
	"net/http"
	"slices"
	"strconv"

	"github.com/go-chi/chi/v5"

	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/proxy"
	"github.com/dockmesh/dockmesh/internal/rbac"
)

// ListProxyDNSProviders returns the stored DNS providers without their
// secret values, and the catalog of supported providers.
//
//	GET /api/v1/proxy/dns-providers
func (h *Handlers) ListProxyDNSProviders(w http.ResponseWriter, r *http.Request) {
	if h.Proxy == nil {
		writeError(w, http.StatusServiceUnavailable, "proxy not configured")
		return
	}
	out, err := h.Proxy.ListDNSProviders(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Route editors pick a provider by name; its settings are for those
	// who manage DNS credentials.
	if !middleware.Allowed(r.Context(), rbac.PermProxyDNSManage) {
		for i := range out.Providers {
			out.Providers[i].Config = map[string]string{}
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// CreateProxyDNSProvider stores a DNS provider. The first one moves the
// proxy to the Caddy image with the DNS modules.
//
//	POST /api/v1/proxy/dns-providers
func (h *Handlers) CreateProxyDNSProvider(w http.ResponseWriter, r *http.Request) {
	if h.Proxy == nil {
		writeError(w, http.StatusServiceUnavailable, "proxy not configured")
		return
	}
	var in proxy.DNSProviderInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	p, err := h.Proxy.CreateDNSProvider(r.Context(), in, h.actorName(r))
	if err != nil {
		writeDNSProviderError(w, err)
		return
	}
	if ch := p.ImageChange; ch != nil {
		h.auditDetached(r, audit.ActionProxyImageUpdate, ch.To, map[string]any{"from": ch.From, "to": ch.To, "reason": "dns-01"})
	}
	h.auditDetached(r, "proxy.dns_provider_create", p.Name, dnsAuditDetails(p, p.SecretsSet))
	writeJSON(w, http.StatusCreated, p)
}

// UpdateProxyDNSProvider changes a DNS provider; secret fields sent empty
// keep their stored value.
//
//	PUT /api/v1/proxy/dns-providers/{id}
func (h *Handlers) UpdateProxyDNSProvider(w http.ResponseWriter, r *http.Request) {
	if h.Proxy == nil {
		writeError(w, http.StatusServiceUnavailable, "proxy not configured")
		return
	}
	id, ok := proxyIDParam(w, r)
	if !ok {
		return
	}
	var in proxy.DNSProviderInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	p, err := h.Proxy.UpdateDNSProvider(r.Context(), id, in, h.actorName(r))
	if err != nil {
		writeDNSProviderError(w, err)
		return
	}
	var replaced []string
	for k, v := range in.Secrets {
		if v != "" {
			replaced = append(replaced, k)
		}
	}
	h.auditDetached(r, "proxy.dns_provider_update", p.Name, dnsAuditDetails(p, orNone(replaced)))
	writeJSON(w, http.StatusOK, p)
}

// DeleteProxyDNSProvider removes a DNS provider no route uses.
//
//	DELETE /api/v1/proxy/dns-providers/{id}
func (h *Handlers) DeleteProxyDNSProvider(w http.ResponseWriter, r *http.Request) {
	if h.Proxy == nil {
		writeError(w, http.StatusServiceUnavailable, "proxy not configured")
		return
	}
	id, ok := proxyIDParam(w, r)
	if !ok {
		return
	}
	p, err := h.Proxy.DeleteDNSProvider(r.Context(), id)
	if err != nil {
		writeDNSProviderError(w, err)
		return
	}
	h.auditDetached(r, "proxy.dns_provider_delete", p.Name, map[string]any{"id": p.ID, "provider": p.Provider})
	w.WriteHeader(http.StatusNoContent)
}

// TestProxyDNSProvider checks credentials against the provider's API.
// With id, secret fields left empty use the stored values.
//
//	POST /api/v1/proxy/dns-providers/test
func (h *Handlers) TestProxyDNSProvider(w http.ResponseWriter, r *http.Request) {
	if h.Proxy == nil {
		writeError(w, http.StatusServiceUnavailable, "proxy not configured")
		return
	}
	var in struct {
		proxy.DNSProviderInput
		ID int64 `json:"id"`
	}
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	res, err := h.Proxy.TestDNSProvider(r.Context(), in.ID, in.DNSProviderInput)
	if err != nil {
		writeDNSProviderError(w, err)
		return
	}
	h.auditDetached(r, "proxy.dns_provider_test", in.Name, map[string]any{"id": in.ID, "provider": in.Provider, "ok": res.OK, "warnings": len(res.Warnings)})
	writeJSON(w, http.StatusOK, res)
}

// dnsAuditDetails names the settings and secret fields that were set,
// never their values.
func dnsAuditDetails(p *proxy.DNSProvider, secrets []string) map[string]any {
	return map[string]any{
		"id": p.ID, "provider": p.Provider, "zone": p.Zone, "config_set": slices.Sorted(maps.Keys(p.Config)), "wildcards": p.Wildcards,
		"resolvers": p.Resolvers, "expires_at": p.ExpiresAt, "secrets_set": secrets,
	}
}

func proxyIDParam(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "invalid id")
		return 0, false
	}
	return id, true
}

func writeDNSProviderError(w http.ResponseWriter, err error) {
	var inErr *proxy.DNSInputError
	switch {
	case errors.As(err, &inErr):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, proxy.ErrDNSProviderNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, proxy.ErrDNSProviderInUse), errors.Is(err, proxy.ErrDNSProviderName),
		errors.Is(err, proxy.ErrVersionReadOnly), errors.Is(err, proxy.ErrProxyNotRunning), errors.Is(err, proxy.ErrDNSModuleMissing),
		errors.Is(err, proxy.ErrDNSNeedsCustomImage):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, proxy.ErrVersionSwitchFailed), errors.Is(err, proxy.ErrImagePull), errors.Is(err, proxy.ErrApplyRejected):
		writeError(w, http.StatusBadGateway, err.Error())
	case errors.Is(err, proxy.ErrSecretsUnavailable):
		writeError(w, http.StatusServiceUnavailable, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, err.Error())
	}
}

// actorName is the username shown as "last changed by".
func (h *Handlers) actorName(r *http.Request) string {
	id := actorID(r)
	if h.Auth != nil && id != "" {
		if u, err := h.Auth.GetUser(r.Context(), id); err == nil {
			return u.Username
		}
	}
	return id
}
