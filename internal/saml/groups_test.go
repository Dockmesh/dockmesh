package saml

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/dockmesh/dockmesh/internal/notices"
	"github.com/dockmesh/dockmesh/internal/rbac"
)

func TestGroupsAreComparedAsSent(t *testing.T) {
	const dn = "cn=admins,ou=groups,dc=example,dc=com"
	tests := []struct {
		name          string
		attrs         string
		delimited     bool
		wantAdmin     bool
		wantUnmatched []string
	}{
		{name: "mapped group", attrs: attribute("groups", "dockmesh-admins"), wantAdmin: true},
		{name: "mapped name after a semicolon", attrs: attribute("groups", "x;dockmesh-admins"),
			wantUnmatched: []string{"x;dockmesh-admins"}},
		{name: "mapped name after a comma", attrs: attribute("groups", "x,dockmesh-admins"),
			wantUnmatched: []string{"x,dockmesh-admins"}},
		{name: "mapped name after a line break", attrs: attribute("groups", "x\ndockmesh-admins"),
			wantUnmatched: []string{"x\ndockmesh-admins"}},
		{name: "mapped name with a space", attrs: attribute("groups", "dockmesh-admins "),
			wantUnmatched: []string{"dockmesh-admins "}},
		{name: "LDAP DN", attrs: attribute("groups", dn), wantAdmin: true},
		{name: "one attribute per group", attrs: attribute("groups", "dockmesh-admins") + attribute("groups", "staff"), wantAdmin: true},
		{name: "no groups", wantUnmatched: []string{}},
		{name: "delimited by semicolons", attrs: attribute("groups", "staff; dockmesh-admins"), delimited: true, wantAdmin: true},
		{name: "delimited by commas", attrs: attribute("groups", "staff,dockmesh-admins"), delimited: true, wantAdmin: true},
		{name: "delimited by line breaks", attrs: attribute("groups", "staff\ndockmesh-admins"), delimited: true, wantAdmin: true},
		{name: "delimited without a match", attrs: attribute("groups", "staff;ops"), delimited: true,
			wantUnmatched: []string{"staff", "ops"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newACSEnv(t)
			global := rbac.Scope{Type: "global"}
			if _, _, err := e.s.UpdateProvider(context.Background(), 1, ProviderInput{
				Slug: "corp", DisplayName: "Corp", Enabled: true, EmailAttribute: "email", GroupsAttribute: "groups",
				GroupsDelimited: &tt.delimited, DefaultRole: "viewer",
				GroupMappings: []GroupMapping{
					{GroupValue: "dockmesh-admins", RoleName: "admin", Scope: global},
					{GroupValue: dn, RoleName: "admin", Scope: global},
				},
			}); err != nil {
				t.Fatal(err)
			}
			pending, body := e.signIn(t, assertionParts{issuer: true, subject: samlNameID, attrs: tt.attrs})
			res, err := e.post(pending, body)
			if err != nil {
				t.Fatal(err)
			}
			var admin bool
			if err := e.s.db.QueryRow(`SELECT COUNT(*) > 0 FROM role_assignments WHERE user_id = ? AND role_name = 'admin'`,
				res.Login.User.ID).Scan(&admin); err != nil {
				t.Fatal(err)
			}
			if admin != tt.wantAdmin {
				t.Errorf("admin = %v, want %v", admin, tt.wantAdmin)
			}
			if !slices.Equal(res.UnmatchedGroups, tt.wantUnmatched) || (res.UnmatchedGroups == nil) != tt.wantAdmin {
				t.Errorf("unmatched groups = %q, want %q", res.UnmatchedGroups, tt.wantUnmatched)
			}
		})
	}
}

func TestGroupValuesNotice(t *testing.T) {
	e := newACSEnv(t)
	ctx := context.Background()
	n := notices.NewService(e.s.db)
	open := func() string {
		t.Helper()
		if err := e.s.SyncGroupValuesNotice(ctx, n); err != nil {
			t.Fatal(err)
		}
		all, err := n.Open(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, o := range all {
			if o.Key == GroupValuesNoticeKey {
				return o.Body
			}
		}
		return ""
	}

	if body := open(); body != "" {
		t.Fatalf("notice for a provider created with the option: %s", body)
	}
	// What the migration leaves in existing rows.
	if _, err := e.s.db.Exec(`UPDATE saml_providers SET groups_delimited = NULL`); err != nil {
		t.Fatal(err)
	}
	if body := open(); !strings.Contains(body, "- Corp\n") {
		t.Fatalf("notice = %q, want Corp listed", body)
	}
	// The next start, and a save that leaves the option out, keep the notice
	// and with it the dismissals.
	save := ProviderInput{Slug: "corp", DisplayName: "Corp", Enabled: true}
	if _, _, err := e.s.UpdateProvider(ctx, 1, save); err != nil {
		t.Fatal(err)
	}
	if body := open(); body == "" {
		t.Fatal("notice gone although nobody set the option")
	}
	var rows int
	if err := e.s.db.QueryRow(`SELECT COUNT(*) FROM notices WHERE key = ?`, GroupValuesNoticeKey).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("notice raised %d times, err %v", rows, err)
	}
	p, err := e.s.GetProvider(ctx, 1)
	if err != nil || p.GroupsDelimited {
		t.Fatalf("existing provider: delimited = %v, err %v; want off", p.GroupsDelimited, err)
	}
	on := true
	save.GroupsDelimited = &on
	if _, _, err := e.s.UpdateProvider(ctx, 1, save); err != nil {
		t.Fatal(err)
	}
	if body := open(); body != "" {
		t.Errorf("notice still open after saving the provider: %s", body)
	}
	save.GroupsDelimited = nil
	if p, _, err = e.s.UpdateProvider(ctx, 1, save); err != nil || !p.GroupsDelimited {
		t.Errorf("a save without the option turned it off, err %v", err)
	}
}
