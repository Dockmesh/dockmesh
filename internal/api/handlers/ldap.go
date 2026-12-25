package handlers

import (
	"cmp"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/auth"
	"github.com/dockmesh/dockmesh/internal/ldapauth"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/go-chi/chi/v5"
)

// -----------------------------------------------------------------------------
// Public
// -----------------------------------------------------------------------------

func (h *Handlers) ListLDAPProvidersPublic(w http.ResponseWriter, r *http.Request) {
	if h.LDAP == nil {
		writeJSON(w, http.StatusOK, []ldapauth.PublicProvider{})
		return
	}
	list, err := h.LDAP.ListEnabledPublic(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, list)
}

type ldapLoginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// LDAPLogin verifies a username+password pair against the named LDAP
// provider and, on success, answers like a local login: a session pair, or
// an MFA challenge for a user with a second factor.
func (h *Handlers) LDAPLogin(w http.ResponseWriter, r *http.Request) {
	if h.LDAP == nil {
		writeError(w, http.StatusServiceUnavailable, "ldap not configured")
		return
	}
	slug := chi.URLParam(r, "slug")
	limitBody(w, r)
	var in ldapLoginRequest
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	if len(in.Username) > 256 {
		writeError(w, http.StatusBadRequest, "username too long")
		return
	}
	ip := clientIP(r)
	account := "ldap:" + slug + ":" + strings.ToLower(strings.TrimSpace(in.Username))
	att, ok := h.ldapLimits.acquire(w, ip, account)
	if !ok {
		return
	}
	res, err := h.LDAP.Authenticate(r.Context(), slug, in.Username, in.Password, r.UserAgent(), ip)
	switch {
	case errors.Is(err, ldapauth.ErrInvalidCredentials):
		for _, b := range h.ldapLimits.finish(att, true) {
			h.auditBlock(r, b.kind, b.key, "ldap_login", auth.BlockRateLimit, b.until)
		}
		if h.Audit != nil {
			h.Audit.WriteLoginFailed(r.Context(), audit.LoginFailure{IP: limitKey(ip), Account: account, Reason: audit.LoginReasonInvalid},
				in.Username, map[string]string{"ip": ip, "kind": "ldap", "provider": slug})
		}
		writeError(w, http.StatusUnauthorized, "invalid credentials")
		return
	case errors.Is(err, ldapauth.ErrProviderNotFound):
		for _, b := range h.ldapLimits.release(att) {
			h.auditBlock(r, b.kind, b.key, "ldap_login", auth.BlockRateLimit, b.until)
		}
		writeError(w, http.StatusNotFound, "provider not found")
		return
	// The password was right for the rest, so only its owner sees them.
	case errors.Is(err, ldapauth.ErrEmailRequired):
		h.ldapLimits.finish(att, false)
		writeError(w, http.StatusBadRequest, "directory account has no email address")
		return
	case errors.Is(err, auth.ErrSSOEmailInUse):
		h.ldapLimits.finish(att, false)
		writeError(w, http.StatusForbidden, "an account with this email already exists")
		return
	case errors.Is(err, auth.ErrSSOAutoCreateOff):
		h.ldapLimits.finish(att, false)
		writeError(w, http.StatusForbidden, "no account is linked to this identity")
		return
	// Directory errors name hosts and DNs; the caller is not signed in.
	case err != nil:
		for _, b := range h.ldapLimits.release(att) {
			h.auditBlock(r, b.kind, b.key, "ldap_login", auth.BlockRateLimit, b.until)
		}
		slog.Warn("ldap: sign-in failed", "provider", slug, "err", err)
		writeError(w, http.StatusBadGateway, "directory sign-in failed")
		return
	}
	h.ldapLimits.finish(att, false)
	// A sign-in that still needs the second factor is audited by LoginMFA.
	if res.User != nil {
		h.audit(r, "auth.sso_login", res.User.ID, map[string]string{"provider": slug, "kind": "ldap"})
	}
	h.auditSSORekey(r, res.RekeyedUser, "ldap", slug)
	writeLogin(w, http.StatusOK, res.LoginResult)
}

// -----------------------------------------------------------------------------
// Admin
// -----------------------------------------------------------------------------

func (h *Handlers) ListLDAPProviders(w http.ResponseWriter, r *http.Request) {
	if h.LDAP == nil {
		writeJSON(w, http.StatusOK, []ldapauth.Provider{})
		return
	}
	list, err := h.LDAP.ListProviders(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (h *Handlers) GetLDAPProvider(w http.ResponseWriter, r *http.Request) {
	if h.LDAP == nil {
		writeError(w, http.StatusServiceUnavailable, "ldap not configured")
		return
	}
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}
	p, err := h.LDAP.GetProvider(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (h *Handlers) CreateLDAPProvider(w http.ResponseWriter, r *http.Request) {
	if h.LDAP == nil {
		writeError(w, http.StatusServiceUnavailable, "ldap not configured")
		return
	}
	var in ldapauth.ProviderInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	if !h.requireIdPGrants(w, r, idpGrants{
		kind: "ldap", slug: in.Slug,
		defaultRole: cmp.Or(in.DefaultRole, rbac.RoleViewer), rules: ldapauth.GroupRules(in.GroupMappings),
	}) {
		return
	}
	p, err := h.LDAP.CreateProvider(r.Context(), in)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	h.audit(r, "ldap.provider_create", p.Slug, nil)
	writeJSON(w, http.StatusCreated, p)
}

func (h *Handlers) UpdateLDAPProvider(w http.ResponseWriter, r *http.Request) {
	if h.LDAP == nil {
		writeError(w, http.StatusServiceUnavailable, "ldap not configured")
		return
	}
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}
	var in ldapauth.ProviderInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	cur, err := h.LDAP.GetProvider(r.Context(), id)
	if err != nil {
		writeProviderLoadError(w, err, ldapauth.ErrProviderNotFound)
		return
	}
	// Sign-ins keep using the stored mappings when the request has none.
	if in.GroupMappings == nil {
		in.GroupMappings = cur.GroupMappings
	}
	if !h.requireIdPGrants(w, r, idpGrants{
		kind: "ldap", slug: cur.Slug,
		defaultRole: cmp.Or(in.DefaultRole, rbac.RoleViewer), rules: ldapauth.GroupRules(in.GroupMappings),
	}) {
		return
	}
	p, unlinked, err := h.LDAP.UpdateProvider(r.Context(), id, in)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	h.audit(r, "ldap.provider_update", idStr, unlinkedDetails(unlinked))
	h.syncSSORekeyNotices(r.Context())
	writeJSON(w, http.StatusOK, p)
}

func (h *Handlers) DeleteLDAPProvider(w http.ResponseWriter, r *http.Request) {
	if h.LDAP == nil {
		writeError(w, http.StatusServiceUnavailable, "ldap not configured")
		return
	}
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}
	cur, err := h.LDAP.GetProvider(r.Context(), id)
	if err != nil {
		writeProviderLoadError(w, err, ldapauth.ErrProviderNotFound)
		return
	}
	if !h.requireManageSSOUsers(w, r, "ldap", cur.Slug, false) {
		return
	}
	unlinked, err := h.LDAP.DeleteProvider(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	h.audit(r, "ldap.provider_delete", idStr, unlinkedDetails(unlinked))
	h.syncSSORekeyNotices(r.Context())
	w.WriteHeader(http.StatusNoContent)
}

// TestLDAPProvider opens a connection + service bind to verify the
// admin's config before users hit it. Failure surfaces as
// {ok:false, error:"…"}.
func (h *Handlers) TestLDAPProvider(w http.ResponseWriter, r *http.Request) {
	if h.LDAP == nil {
		writeError(w, http.StatusServiceUnavailable, "ldap not configured")
		return
	}
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}
	if terr := h.LDAP.TestConnection(r.Context(), id); terr != nil {
		_ = h.LDAP.RecordProviderTest(r.Context(), id, false, terr.Error())
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":    false,
			"error": terr.Error(),
		})
		return
	}
	_ = h.LDAP.RecordProviderTest(r.Context(), id, true, "")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
