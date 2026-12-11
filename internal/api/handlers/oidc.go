package handlers

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/dockmesh/dockmesh/internal/auth"
	"github.com/dockmesh/dockmesh/internal/oidc"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/go-chi/chi/v5"
)

const oidcStateCookie = "dockmesh_oidc"

// oidcStateClaims wraps a Pending payload in a signed JWT so we can
// round-trip it via an httpOnly cookie.
type oidcStateClaims struct {
	Pending *oidc.Pending `json:"p"`
	auth.TypedClaims
}

// -----------------------------------------------------------------------------
// Public (unauthenticated) endpoints
// -----------------------------------------------------------------------------

// ListOIDCProvidersPublic is called by the login page to render SSO buttons.
func (h *Handlers) ListOIDCProvidersPublic(w http.ResponseWriter, r *http.Request) {
	if h.OIDC == nil {
		writeJSON(w, http.StatusOK, []oidc.PublicProvider{})
		return
	}
	list, err := h.OIDC.ListEnabledPublic(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, list)
}

// OIDCLogin redirects the browser to the provider's authorization URL.
func (h *Handlers) OIDCLogin(w http.ResponseWriter, r *http.Request) {
	if h.OIDC == nil {
		writeError(w, http.StatusServiceUnavailable, "oidc not configured")
		return
	}
	slug := chi.URLParam(r, "slug")
	url, pending, err := h.OIDC.StartLogin(r.Context(), slug)
	if err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}

	// Persist the pending state as a signed short-lived cookie.
	token, err := h.Auth.TokenKeys().Sign(auth.KindOIDCState, 5*time.Minute, &oidcStateClaims{Pending: pending})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	h.setStateCookie(w, r, oidcStateCookie, token, 300)
	http.Redirect(w, r, url, http.StatusFound)
}

// OIDCCallback handles the provider redirect, completes the exchange,
// provisions the user, and redirects to the SPA with a one-time code in the
// query string.
func (h *Handlers) OIDCCallback(w http.ResponseWriter, r *http.Request) {
	if h.OIDC == nil {
		writeError(w, http.StatusServiceUnavailable, "oidc not configured")
		return
	}

	// Handle provider-side error (user clicked "Deny" etc.).
	if errStr := r.URL.Query().Get("error"); errStr != "" {
		ssoErrorRedirect(w, r, errStr)
		return
	}

	c, err := r.Cookie(oidcStateCookie)
	if err != nil {
		writeError(w, http.StatusBadRequest, "missing state cookie")
		return
	}
	// Clear the cookie immediately.
	h.setStateCookie(w, r, oidcStateCookie, "", -1)

	claims := &oidcStateClaims{}
	if err := h.Auth.TokenKeys().Parse(auth.KindOIDCState, c.Value, claims); err != nil {
		writeError(w, http.StatusUnauthorized, "invalid state cookie")
		return
	}
	if claims.Pending == nil {
		writeError(w, http.StatusUnauthorized, "invalid state cookie")
		return
	}

	code := r.URL.Query().Get("code")
	state := r.URL.Query().Get("state")
	if code == "" {
		writeError(w, http.StatusBadRequest, "missing code")
		return
	}

	res, err := h.OIDC.HandleCallback(r.Context(), claims.Pending, code, state, r.UserAgent(), clientIP(r))
	if errors.Is(err, oidc.ErrInvalidState) {
		writeError(w, http.StatusUnauthorized, "state mismatch")
		return
	}
	if err != nil {
		// Log the full error for debugging but show a friendly message.
		http.Redirect(w, r, "/login?sso_error="+encodeQuery(err.Error()), http.StatusFound)
		return
	}
	if res.User != nil {
		h.audit(r, "auth.sso_login", res.User.ID, map[string]string{"provider": claims.Pending.Slug})
	}

	h.finishSSOLogin(w, r, res)
}

// -----------------------------------------------------------------------------
// Admin endpoints
// -----------------------------------------------------------------------------

func (h *Handlers) ListOIDCProviders(w http.ResponseWriter, r *http.Request) {
	if h.OIDC == nil {
		writeJSON(w, http.StatusOK, []oidc.Provider{})
		return
	}
	list, err := h.OIDC.ListProviders(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (h *Handlers) CreateOIDCProvider(w http.ResponseWriter, r *http.Request) {
	if h.OIDC == nil {
		writeError(w, http.StatusServiceUnavailable, "oidc not configured")
		return
	}
	var in oidc.ProviderInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	if !h.requireIdPGrants(w, r, idpGrants{
		kind: "oidc", slug: in.Slug, emailLink: in.AllowEmailLink,
		defaultRole: cmp.Or(in.DefaultRole, rbac.RoleViewer), rules: oidc.GroupRules(in.GroupMappings),
	}) {
		return
	}
	p, err := h.OIDC.CreateProvider(r.Context(), in)
	if err != nil {
		status, msg := http.StatusBadRequest, err.Error()
		if strings.Contains(msg, "UNIQUE constraint failed: oidc_providers.slug") {
			status, msg = http.StatusConflict, "a provider with that slug already exists"
		}
		writeError(w, status, msg)
		return
	}
	h.audit(r, "oidc.provider_create", p.Slug, nil)
	writeJSON(w, http.StatusCreated, p)
}

func (h *Handlers) UpdateOIDCProvider(w http.ResponseWriter, r *http.Request) {
	if h.OIDC == nil {
		writeError(w, http.StatusServiceUnavailable, "oidc not configured")
		return
	}
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}
	var in oidc.ProviderInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	cur, err := h.OIDC.GetProvider(r.Context(), id)
	if err != nil {
		writeProviderLoadError(w, err, oidc.ErrProviderNotFound)
		return
	}
	// Sign-ins keep using the stored mappings when the request has none.
	if in.GroupMappings == nil {
		in.GroupMappings = cur.GroupMappings
	}
	if !h.requireIdPGrants(w, r, idpGrants{
		kind: "oidc", slug: cur.Slug, emailLink: in.AllowEmailLink,
		// Stored as sent: an empty one gives no access.
		defaultRole: in.DefaultRole, rules: oidc.GroupRules(in.GroupMappings),
	}) {
		return
	}
	p, unlinked, err := h.OIDC.UpdateProvider(r.Context(), id, in)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	h.audit(r, "oidc.provider_update", idStr, unlinkedDetails(unlinked))
	h.syncSSORekeyNotices(r.Context())
	writeJSON(w, http.StatusOK, p)
}

func (h *Handlers) DeleteOIDCProvider(w http.ResponseWriter, r *http.Request) {
	if h.OIDC == nil {
		writeError(w, http.StatusServiceUnavailable, "oidc not configured")
		return
	}
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}
	cur, err := h.OIDC.GetProvider(r.Context(), id)
	if err != nil {
		writeProviderLoadError(w, err, oidc.ErrProviderNotFound)
		return
	}
	if !h.requireManageSSOUsers(w, r, "oidc", cur.Slug, false) {
		return
	}
	unlinked, err := h.OIDC.DeleteProvider(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	h.audit(r, "oidc.provider_delete", idStr, unlinkedDetails(unlinked))
	h.syncSSORekeyNotices(r.Context())
	w.WriteHeader(http.StatusNoContent)
}

// TestOIDCDiscovery validates a candidate issuer URL without saving it.
// Called from the Add/Edit provider modal so admins find a bad issuer
// BEFORE users hit "Sign in with …" and see a 404 about mismatched
// TestOIDCProvider runs discovery against a configured provider's
// stored issuer URL and persists the result (last_tested_at +
// last_test_ok / last_test_error). The frontend renders a green/red
// dot next to the provider based on these fields.
//
//	POST /api/v1/oidc/providers/{id}/test
func (h *Handlers) TestOIDCProvider(w http.ResponseWriter, r *http.Request) {
	if h.OIDC == nil {
		writeError(w, http.StatusServiceUnavailable, "oidc not configured")
		return
	}
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}
	prov, err := h.OIDC.GetProvider(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusNotFound, "provider not found")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	report, derr := h.OIDC.TestDiscovery(ctx, prov.IssuerURL)
	if derr != nil {
		_ = h.OIDC.RecordProviderTest(r.Context(), id, false, derr.Error())
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":    false,
			"error": derr.Error(),
		})
		return
	}
	_ = h.OIDC.RecordProviderTest(r.Context(), id, true, "")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                     true,
		"issuer":                 report.Issuer,
		"authorization_endpoint": report.AuthorizationEndpoint,
		"token_endpoint":         report.TokenEndpoint,
		"userinfo_endpoint":      report.UserinfoEndpoint,
	})
}

// issuer. Returns { ok: true, issuer, endpoints } on success.
func (h *Handlers) TestOIDCDiscovery(w http.ResponseWriter, r *http.Request) {
	if h.OIDC == nil {
		writeError(w, http.StatusServiceUnavailable, "oidc not configured")
		return
	}
	var in struct {
		IssuerURL string `json:"issuer_url"`
	}
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	in.IssuerURL = strings.TrimSpace(in.IssuerURL)
	if in.IssuerURL == "" {
		writeError(w, http.StatusBadRequest, "issuer_url required")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	report, err := h.OIDC.TestDiscovery(ctx, in.IssuerURL)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":    false,
			"error": err.Error(),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                     true,
		"issuer":                 report.Issuer,
		"authorization_endpoint": report.AuthorizationEndpoint,
		"token_endpoint":         report.TokenEndpoint,
		"userinfo_endpoint":      report.UserinfoEndpoint,
	})
}

// ReloadOIDCProviders flushes the OIDC provider cache so the next
// login re-discovers every issuer from scratch. Useful when IdP
// config changes without touching the Dockmesh DB rows.
func (h *Handlers) ReloadOIDCProviders(w http.ResponseWriter, r *http.Request) {
	if h.OIDC == nil {
		writeError(w, http.StatusServiceUnavailable, "oidc not configured")
		return
	}
	h.OIDC.ReloadAll()
	h.audit(r, "oidc.reload", "", nil)
	writeJSON(w, http.StatusOK, map[string]string{"status": "reloaded"})
}

func encodeQuery(s string) string {
	// Minimal encoder so we don't need net/url dep just for this helper.
	return (&queryEscaper{s: s}).escape()
}

type queryEscaper struct{ s string }

func (q *queryEscaper) escape() string {
	out := make([]byte, 0, len(q.s))
	for i := 0; i < len(q.s); i++ {
		c := q.s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' {
			out = append(out, c)
		} else {
			out = append(out, '%', hexChar(c>>4), hexChar(c&0xf))
		}
	}
	return string(out)
}

func hexChar(b byte) byte {
	if b < 10 {
		return '0' + b
	}
	return 'a' + (b - 10)
}
