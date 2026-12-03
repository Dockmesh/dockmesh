package handlers

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/saml"
)

func TestRefusedSAMLResponseIsExplainedAndAudited(t *testing.T) {
	e := newAuthzEnv(t)
	e.h.Audit = audit.NewService(e.db, "")
	e.h.SAML = saml.NewService(e.db, e.h.Auth, nil, "https://dm.example.com")
	metadata := `<EntityDescriptor xmlns="urn:oasis:names:tc:SAML:2.0:metadata" entityID="https://idp.example">
		<IDPSSODescriptor protocolSupportEnumeration="urn:oasis:names:tc:SAML:2.0:protocol">
		<SingleSignOnService Binding="urn:oasis:names:tc:SAML:2.0:bindings:HTTP-Redirect" Location="https://idp.example/sso"/>
		</IDPSSODescriptor></EntityDescriptor>`
	if _, err := e.db.Exec(`INSERT INTO saml_providers (slug, display_name, entity_id, sso_url, idp_metadata_xml, idp_cert_pem, nameid_format, enabled)
		VALUES ('corp', 'Corp', 'https://idp.example', 'https://idp.example/sso', ?, '', ?, 1)`, metadata, saml.NameIDPersistent); err != nil {
		t.Fatal(err)
	}
	r := chi.NewRouter()
	r.Get("/auth/saml/{slug}/login", e.h.SAMLLogin)
	r.Post("/auth/saml/{slug}/acs", e.h.SAMLACS)

	login := httptest.NewRecorder()
	r.ServeHTTP(login, httptest.NewRequest(http.MethodGet, "/auth/saml/corp/login", nil))
	if login.Code != http.StatusFound {
		t.Fatalf("login: %d %s", login.Code, login.Body)
	}

	form := url.Values{"SAMLResponse": {base64.StdEncoding.EncodeToString([]byte("<no-response/>"))}}
	req := httptest.NewRequest(http.MethodPost, "/auth/saml/corp/acs", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for _, c := range login.Result().Cookies() {
		req.AddCookie(c)
	}
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	if loc := rr.Header().Get("Location"); rr.Code != http.StatusFound || loc != "/login?sso_error="+saml.RefusedInvalid {
		t.Errorf("got %d %q, want a redirect with code %s", rr.Code, loc, saml.RefusedInvalid)
	}
	var target, details string
	if err := e.db.QueryRow(`SELECT target, details FROM audit_log WHERE action = ?`, audit.ActionLoginFailed).Scan(&target, &details); err != nil {
		t.Fatal(err)
	}
	if target != "corp" || !strings.Contains(details, `"kind":"saml"`) || !strings.Contains(details, "response") {
		t.Errorf("audit entry: target %q, details %s", target, details)
	}
}
