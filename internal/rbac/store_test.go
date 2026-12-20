package rbac

import (
	"context"
	"database/sql"
	"slices"
	"testing"

	_ "modernc.org/sqlite"
)

// A role keeps the merged extra only if it had both old ones; one alone
// would gain the other's permission.
func TestLoadRolesMergesExtras(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{
		`CREATE TABLE roles (name TEXT PRIMARY KEY, display TEXT, description TEXT, builtin INTEGER)`,
		`CREATE TABLE role_levels (role_name TEXT, area TEXT, level TEXT)`,
		`CREATE TABLE role_extras (role_name TEXT, extra TEXT)`,
		`INSERT INTO roles VALUES ('dns-only', 'DNS', '', 0), ('both', 'Both', '', 0)`,
		`INSERT INTO role_extras VALUES ('dns-only', 'proxy_dns'), ('both', 'proxy_certs'), ('both', 'proxy_dns'), ('both', 'terminal')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	roles, err := LoadRoles(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{"dns-only": {}, "both": {"proxy_credentials", "terminal"}}
	for _, r := range roles {
		if !slices.Equal(r.Extras, want[r.Name]) {
			t.Errorf("%s extras = %v, want %v", r.Name, r.Extras, want[r.Name])
		}
		perms := PermsFor(r.Levels, r.Extras)
		if both := r.Name == "both"; perms[PermProxyDNSManage] != both || perms[PermProxyCertsManage] != both {
			t.Errorf("%s: proxy.dns.manage %v, proxy.certs.manage %v, want %v", r.Name, perms[PermProxyDNSManage], perms[PermProxyCertsManage], both)
		}
	}
}
