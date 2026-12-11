package handlers

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/ldapauth"
)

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

// A wrong password is audited and counts towards the account's limit; an
// unreachable directory neither counts nor clears earlier failures.
func TestLDAPLoginFailuresCountAndAreAudited(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()

	e := newAuthzEnv(t)
	e.h.Audit = audit.NewService(e.db, "")
	e.h.LDAP = ldapauth.NewService(e.db, e.h.Auth, nil)
	e.h.ldapLimits = newAuthLimits(loginIPMax, 3, loginIPWindow)
	if _, err := e.h.LDAP.CreateProvider(context.Background(), ldapauth.ProviderInput{
		Slug: "lab", DisplayName: "Lab", Host: "127.0.0.1", Port: port, TLSMode: "none",
		UserSearchBase: "dc=example", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	e.router.Post("/auth/ldap/{slug}/login", e.h.LDAPLogin)
	post := func(password string) int {
		rec := httptest.NewRecorder()
		e.router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/auth/ldap/lab/login",
			strings.NewReader(`{"username":"ann","password":"`+password+`"}`)))
		return rec.Code
	}

	for i, tt := range []struct {
		password string
		want     int
	}{
		{"", http.StatusUnauthorized},
		{"", http.StatusUnauthorized},
		{"pw", http.StatusBadGateway},
		{"", http.StatusUnauthorized},
		{"pw", http.StatusTooManyRequests},
	} {
		if got := post(tt.password); got != tt.want {
			t.Fatalf("attempt %d: status %d, want %d", i+1, got, tt.want)
		}
	}
	var failed, blocked int
	if err := e.db.QueryRow(`SELECT COUNT(*) FILTER (WHERE action = ?), COUNT(*) FILTER (WHERE action = ?) FROM audit_log`,
		audit.ActionLoginFailed, audit.ActionLoginBlocked).Scan(&failed, &blocked); err != nil {
		t.Fatal(err)
	}
	if failed == 0 || blocked != 1 {
		t.Errorf("audit: %d failed sign-ins, %d blocks; want some and 1", failed, blocked)
	}
}
