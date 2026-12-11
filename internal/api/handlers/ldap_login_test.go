package handlers

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dockmesh/dockmesh/internal/ldapauth"
)

// The caller of the LDAP sign-in is not signed in, so directory errors,
// which name hosts and DNs, stay in the server log.
func TestLDAPLoginHidesDirectoryErrors(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()

	e := newAuthzEnv(t)
	e.h.LDAP = ldapauth.NewService(e.db, e.h.Auth, nil)
	if _, err := e.h.LDAP.CreateProvider(context.Background(), ldapauth.ProviderInput{
		Slug: "lab", DisplayName: "Lab", Host: "127.0.0.1", Port: port, TLSMode: "none",
		UserSearchBase: "dc=hidden,dc=example", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	e.router.Post("/auth/ldap/{slug}/login", e.h.LDAPLogin)

	tests := []struct {
		slug     string
		body     string
		wantCode int
		want     string
	}{
		{"lab", `{"username":"ann","password":"pw"}`, http.StatusBadGateway, `"code":"ldap_signin_failed"`},
		{"lab", `{"username":"ann","password":""}`, http.StatusUnauthorized, `"code":"invalid_credentials"`},
		{"other", `{"username":"ann","password":"pw"}`, http.StatusNotFound, `"code":"provider_not_found"`},
	}
	for _, tt := range tests {
		req := httptest.NewRequest(http.MethodPost, "/auth/ldap/"+tt.slug+"/login", strings.NewReader(tt.body))
		rec := httptest.NewRecorder()
		e.router.ServeHTTP(rec, req)
		got := rec.Body.String()
		if rec.Code != tt.wantCode || !strings.Contains(got, tt.want) {
			t.Errorf("%s %s: %d %s, want %d with %s", tt.slug, tt.body, rec.Code, got, tt.wantCode, tt.want)
		}
		if strings.Contains(got, "127.0.0.1") || strings.Contains(got, "dc=hidden") {
			t.Errorf("%s: response names the directory: %s", tt.slug, got)
		}
	}
}
