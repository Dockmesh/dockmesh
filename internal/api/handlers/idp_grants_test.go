package handlers

import (
	"encoding/base64"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/ldapauth"
	"github.com/dockmesh/dockmesh/internal/oauth2auth"
	"github.com/dockmesh/dockmesh/internal/oidc"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/saml"
)

// An update that leaves out the group mappings keeps the stored ones, so
// they count as granted by it.
func TestIdPUpdateChecksWhatTheProviderGrants(t *testing.T) {
	cert := httptest.NewTLSServer(nil)
	defer cert.Close()
	metadata := func(entity string) string {
		return fmt.Sprintf(`<EntityDescriptor xmlns="urn:oasis:names:tc:SAML:2.0:metadata" entityID="%s">
			<IDPSSODescriptor protocolSupportEnumeration="urn:oasis:names:tc:SAML:2.0:protocol">
			<KeyDescriptor use="signing"><KeyInfo xmlns="http://www.w3.org/2000/09/xmldsig#"><X509Data><X509Certificate>%s</X509Certificate></X509Data></KeyInfo></KeyDescriptor>
			<SingleSignOnService Binding="urn:oasis:names:tc:SAML:2.0:bindings:HTTP-Redirect" Location="%s/sso"/>
			</IDPSSODescriptor></EntityDescriptor>`, entity, base64.StdEncoding.EncodeToString(cert.Certificate().Raw), entity)
	}
	ldapProvider := func(host string) map[string]any {
		return map[string]any{"host": host, "user_search_base": "dc=corp"}
	}
	oauth2Provider := func(base string) map[string]any {
		return map[string]any{"authorization_url": base + "/auth", "token_url": base + "/token", "userinfo_url": base + "/me",
			"client_id": "c", "client_secret": "s"}
	}
	tests := []struct {
		kind               string
		groupKey, roleKey  string
		provider, attacker map[string]any
		emailLink          bool
	}{
		{"oidc", "group_value", "role_name", map[string]any{"issuer_url": "https://idp.test", "client_id": "c", "client_secret": "s"},
			map[string]any{"issuer_url": "https://evil.test", "client_id": "c"}, true},
		{"saml", "group", "role", map[string]any{"idp_metadata_xml": metadata("https://idp.test")},
			map[string]any{"idp_metadata_xml": metadata("https://evil.test")}, false},
		{"ldap", "group", "role", ldapProvider("idp.test"), ldapProvider("evil.test"), false},
		{"oauth2", "group", "role", oauth2Provider("https://idp.test"), oauth2Provider("https://evil.test"), true},
	}
	for _, tt := range tests {
		t.Run(tt.kind, func(t *testing.T) {
			e := newScopeEnv(t)
			e.h.OIDC = oidc.NewService(e.db, e.h.Auth, nil, "http://dockmesh.test")
			e.h.SAML = saml.NewService(e.db, e.h.Auth, nil, "http://dockmesh.test")
			e.h.LDAP = ldapauth.NewService(e.db, e.h.Auth, nil)
			e.h.OAuth2 = oauth2auth.NewService(e.db, e.h.Auth, nil, "http://dockmesh.test")
			e.router.Group(func(r chi.Router) {
				r.Use(middleware.NewAuth(e.h.Auth))
				r.Use(middleware.RequirePerm(rbac.PermSystemUpdate))
				r.Post("/oidc/providers", e.h.CreateOIDCProvider)
				r.Put("/oidc/providers/{id}", e.h.UpdateOIDCProvider)
				r.Delete("/oidc/providers/{id}", e.h.DeleteOIDCProvider)
				r.Post("/saml/providers", e.h.CreateSAMLProvider)
				r.Put("/saml/providers/{id}", e.h.UpdateSAMLProvider)
				r.Delete("/saml/providers/{id}", e.h.DeleteSAMLProvider)
				r.Post("/ldap/providers", e.h.CreateLDAPProvider)
				r.Put("/ldap/providers/{id}", e.h.UpdateLDAPProvider)
				r.Delete("/ldap/providers/{id}", e.h.DeleteLDAPProvider)
				r.Post("/oauth2/providers", e.h.CreateOAuth2Provider)
				r.Put("/oauth2/providers/{id}", e.h.UpdateOAuth2Provider)
				r.Delete("/oauth2/providers/{id}", e.h.DeleteOAuth2Provider)
			})
			viewer, _ := e.h.Roles.RolePerms(rbac.RoleViewer)
			e.role("settings-mgr", append(slices.Collect(maps.Keys(viewer)), rbac.PermSystemUpdate))
			e.role("settings-only", []rbac.Perm{rbac.PermSystemUpdate})
			root := e.user("root", "admin")
			e.user("mgr", "settings-mgr")
			e.user("only", "settings-only")
			admin, mgr, only := e.login("root").AccessToken, e.login("mgr").AccessToken, e.login("only").AccessToken

			base := "/" + tt.kind + "/providers"
			do := func(what, method, path, tok string, want int, parts ...map[string]any) {
				t.Helper()
				body := map[string]any{"slug": "corp", "display_name": "Corp", "enabled": true}
				for _, p := range parts {
					maps.Copy(body, p)
				}
				if rr := e.do(method, path, tok, body); rr.Code != want {
					t.Errorf("%s: %d %s, want %d", what, rr.Code, rr.Body, want)
				}
			}
			exec := func(q string, args ...any) {
				t.Helper()
				if _, err := e.db.Exec(q, args...); err != nil {
					t.Fatal(err)
				}
			}
			mappings := func() (n int) {
				t.Helper()
				if err := e.db.QueryRow(`SELECT COUNT(*) FROM ` + tt.kind + `_provider_group_mappings WHERE role_name = 'admin'`).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			}
			adminGroup := map[string]any{"group_mappings": []map[string]any{{tt.groupKey: "admins", tt.roleKey: "admin"}}}
			noGroups := map[string]any{"group_mappings": []map[string]any{}}
			viewerRole := map[string]any{"default_role": "viewer"}

			do("create without a default role, which gives viewer", http.MethodPost, base, only, http.StatusForbidden, tt.provider)
			do("admin creates", http.MethodPost, base, admin, http.StatusCreated, tt.provider, viewerRole, adminGroup)
			do("manager repoints, mappings left out", http.MethodPut, base+"/1", mgr, http.StatusForbidden, tt.attacker, viewerRole)
			do("admin repoints, mappings left out", http.MethodPut, base+"/1", admin, http.StatusOK, tt.attacker, viewerRole)
			if n := mappings(); n != 1 {
				t.Errorf("%d admin mappings after an update without mappings, want 1", n)
			}
			do("manager removes the mappings", http.MethodPut, base+"/1", mgr, http.StatusOK, tt.provider, viewerRole, noGroups)

			exec(`UPDATE users SET `+tt.kind+`_provider = 'corp', `+tt.kind+`_subject = 'root' WHERE id = ?`, root.ID)
			do("manager updates with an admin linked", http.MethodPut, base+"/1", mgr, http.StatusForbidden, tt.provider, viewerRole)
			do("admin updates with an admin linked", http.MethodPut, base+"/1", admin, http.StatusOK, tt.provider, viewerRole)
			do("manager deletes with an admin linked", http.MethodDelete, base+"/1", mgr, http.StatusForbidden)
			badScope := map[string]any{"group_mappings": []map[string]any{{tt.groupKey: "g", tt.roleKey: "viewer", "scope": map[string]any{"type": "bogus"}}}}
			do("invalid scope", http.MethodPut, base+"/1", admin, http.StatusBadRequest, tt.attacker, viewerRole, badScope)
			do("unknown provider", http.MethodPut, base+"/99", admin, http.StatusNotFound, tt.provider, viewerRole)
			exec(`UPDATE users SET ` + tt.kind + `_provider = NULL, ` + tt.kind + `_subject = NULL`)

			op := e.user("op", "operator")
			exec(`UPDATE users SET email = 'op@corp.test' WHERE id = ?`, op.ID)
			link := map[string]any{"allow_email_link": true}
			want := http.StatusOK
			if tt.emailLink {
				want = http.StatusForbidden
			}
			do("manager turns on email linking", http.MethodPut, base+"/1", mgr, want, tt.provider, viewerRole, link)
			exec(`UPDATE users SET ldap_provider = 'other', ldap_subject = 'op' WHERE id = ?`, op.ID)
			do("manager turns on email linking, account linked elsewhere", http.MethodPut, base+"/1", mgr, want, tt.provider, viewerRole, link)
			do("admin turns on email linking", http.MethodPut, base+"/1", admin, http.StatusOK, tt.provider, viewerRole, link)
			do("manager deletes without linked accounts", http.MethodDelete, base+"/1", mgr, http.StatusNoContent)
		})
	}
}
