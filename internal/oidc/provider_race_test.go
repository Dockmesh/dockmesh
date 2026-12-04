package oidc

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/dockmesh/dockmesh/internal/auth"
	"github.com/dockmesh/dockmesh/internal/db/dbtest"
)

// An issuer that holds its discovery request open must not get the mappings
// saved meanwhile for another issuer.
func TestDiscoveryKeepsTheMappingsOfItsIssuer(t *testing.T) {
	ctx := context.Background()
	database, err := dbtest.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	s := NewService(database, auth.NewService(database, []byte("0123456789abcdef0123456789abcdef")), nil, "")
	var id int64
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		for _, q := range []string{
			`UPDATE oidc_providers SET issuer_url = 'https://sso.example' WHERE id = ?`,
			`INSERT INTO oidc_provider_group_mappings (provider_id, group_value, role_name) VALUES (?, 'admins', 'admin')`,
		} {
			if _, err := database.Exec(q, id); err != nil {
				t.Error(err)
			}
		}
		fmt.Fprintf(w, `{"issuer":%q,"authorization_endpoint":"%[1]s/a","token_endpoint":"%[1]s/t","jwks_uri":"%[1]s/k"}`, srv.URL)
	}))
	defer srv.Close()
	p, err := s.CreateProvider(ctx, ProviderInput{Slug: "kc", IssuerURL: srv.URL, ClientID: "c", ClientSecret: "s", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	id = p.ID
	c, err := s.ensureProvider(ctx, id, srv.URL, "c")
	if err != nil {
		t.Fatal(err)
	}
	if len(c.config.GroupMappings) != 0 {
		t.Errorf("mappings = %v, want none", c.config.GroupMappings)
	}
	s.cache = map[int64]*cachedProvider{}
	if _, err := s.ensureProvider(ctx, id, srv.URL, "c"); !errors.Is(err, errProviderChanged) {
		t.Errorf("old issuer after the change: %v, want %v", err, errProviderChanged)
	}
}
