package setup

import (
	"context"
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"testing"

	"github.com/dockmesh/dockmesh/internal/pki"
)

func TestCheckURLTrustsOwnCertificate(t *testing.T) {
	issue := func(hosts ...string) *tls.Certificate {
		t.Helper()
		m, err := pki.New(t.TempDir(), nil)
		if err != nil {
			t.Fatal(err)
		}
		cert, err := m.EnsureUICert(hosts)
		if err != nil {
			t.Fatal(err)
		}
		return cert
	}
	own := ownTestAddr(t)
	covered, uncovered, foreign := issue(own.String()), issue("dm.example.org"), issue(own.String())
	tests := []struct {
		name          string
		serve, trust  *tls.Certificate
		code          int
		status, issue string
		reachable     bool
	}{
		{name: "covers the host", serve: covered, trust: covered, code: 200, status: "ok", reachable: true},
		{name: "other name", serve: uncovered, trust: uncovered, code: 200, status: "warn", issue: IssueURLCertName, reachable: true},
		{name: "another CA", serve: foreign, trust: covered, code: 200, status: "fail"},
		{name: "another CA and name", serve: uncovered, trust: covered, code: 200, status: "fail"},
		{name: "server error", serve: uncovered, trust: uncovered, code: 503, status: "warn"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.code)
			}))
			srv.Listener.Close()
			srv.Listener = listenOn(t, own)
			srv.TLS = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{*tt.serve}}
			srv.StartTLS()
			defer srv.Close()
			u, err := url.Parse(srv.URL)
			if err != nil {
				t.Fatal(err)
			}
			port := netip.MustParseAddrPort(u.Host).Port()
			got := checkURL(context.Background(), srv.URL, true, defaultURLGuard(port), tt.trust.Leaf)
			if got.Status != tt.status || got.Issue != tt.issue || got.Reachable != tt.reachable {
				t.Errorf("checkURL = %+v, want %s %q reachable %v", got, tt.status, tt.issue, tt.reachable)
			}
		})
	}
}
