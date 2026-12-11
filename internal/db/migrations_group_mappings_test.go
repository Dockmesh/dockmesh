package db

import (
	"path/filepath"
	"slices"
	"testing"
)

func TestGroupMappingsTrimmedMigration(t *testing.T) {
	t.Parallel()
	database, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if err := migrateUpTo(database, "20261204180359_saml_groups_delimited.sql"); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO ldap_providers (id, slug, display_name, host, user_search_base) VALUES (1, 'corp', 'Corp', 'dc1', 'dc=corp')`,
		`INSERT INTO oidc_providers (id, slug, display_name, issuer_url, client_id, client_secret) VALUES (1, 'kc', 'KC', 'https://kc', 'c', 's')`,
		`INSERT INTO ldap_provider_group_mappings (provider_id, group_value, role_name) VALUES
		 (1, 'TestGruppe ', 'admin'), (1, 'Test Admin Gruppe', 'operator'), (1, ' ' || char(9), 'admin'),
		 (1, 'ops', 'viewer'), (1, ' ops', 'viewer'), (1, ' ops', 'operator'), (1, 'nbsp' || char(160), 'admin')`,
		`INSERT INTO oidc_provider_group_mappings (provider_id, group_value, role_name) VALUES (1, char(9) || 'devs' || char(10), 'deployer')`,
	} {
		if _, err := database.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	want := map[string][]string{
		"ldap_provider_group_mappings": {"Test Admin Gruppe|operator", "TestGruppe|admin", "nbsp\u00a0|admin", "ops|operator", "ops|viewer"},
		"oidc_provider_group_mappings": {"devs|deployer"},
	}
	for range 2 {
		if err := Migrate(database); err != nil {
			t.Fatal(err)
		}
		for table, w := range want {
			rows, err := database.Query(`SELECT group_value || '|' || role_name FROM ` + table + ` ORDER BY 1`)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for rows.Next() {
				var v string
				if err := rows.Scan(&v); err != nil {
					t.Fatal(err)
				}
				got = append(got, v)
			}
			rows.Close()
			if !slices.Equal(got, w) {
				t.Errorf("%s: got %q, want %q", table, got, w)
			}
		}
	}
}
