package notifications

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/dockmesh/dockmesh/internal/db/dbtest"
	"github.com/dockmesh/dockmesh/internal/rbac"
)

type fakeUsers map[string]*rbac.Access

func (f fakeUsers) ListActiveUserIDs(context.Context) ([]string, error) {
	ids := make([]string, 0, len(f))
	for id := range f {
		ids = append(ids, id)
	}
	return ids, nil
}

func (f fakeUsers) AccessFor(id string) *rbac.Access {
	if a, ok := f[id]; ok {
		return a
	}
	return &rbac.Access{}
}

// viewStacks holds stacks.view on scopes (none: everything).
func viewStacks(scopes ...rbac.Scope) *rbac.Access {
	return &rbac.Access{Authenticated: true, Grants: []rbac.Grant{{Perms: map[rbac.Perm]bool{rbac.PermStacksView: true}, Scopes: scopes}}}
}

type fakeTags map[string][]string

func (f fakeTags) Tags(id string) []string { return f[id] }

func TestEmitFanOutHonoursPermissionAndScope(t *testing.T) {
	database, err := dbtest.Open(filepath.Join(t.TempDir(), "n.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	for _, id := range []string{"admin", "viewer", "noperm", "hostA", "stackY", "tagged"} {
		if _, err := database.Exec(`INSERT INTO users (id, username, password) VALUES (?, ?, 'x')`, id, id); err != nil {
			t.Fatal(err)
		}
	}
	users := fakeUsers{
		"admin":  viewStacks(),
		"viewer": viewStacks(),
		"noperm": {Authenticated: true},
		"hostA":  viewStacks(rbac.Scope{Type: rbac.ScopeHost, Host: "a"}),
		"stackY": viewStacks(rbac.Scope{Type: rbac.ScopeStack, Value: "y"}),
		"tagged": viewStacks(rbac.Scope{Type: rbac.ScopeHostTag, Value: "dev"}),
	}
	svc := NewService(database)
	svc.SetUserDirectory(users)
	svc.SetAccessChecker(&RBACAccess{Access: users, Tags: fakeTags{"b": {"prod"}, "c": {"dev"}}})

	tests := []struct {
		name string
		in   EmitInput
		want []string
	}{
		{"stack on host b", EmitInput{Kind: KindDeployOK, Title: "t2", Perm: rbac.PermStacksView, HostID: "b", StackName: "x"}, []string{"admin", "viewer"}},
		{"stack y on host b", EmitInput{Kind: KindDeployOK, Title: "t3", Perm: rbac.PermStacksView, HostID: "b", StackName: "y"}, []string{"admin", "viewer", "stackY"}},
		{"stack on host a", EmitInput{Kind: KindDeployOK, Title: "t4", Perm: rbac.PermStacksView, HostID: "a", StackName: "x"}, []string{"admin", "viewer", "hostA"}},
		{"hostless event", EmitInput{Kind: KindAlertFire, Title: "t5", Perm: rbac.PermStacksView}, []string{"admin", "viewer", "hostA", "stackY", "tagged"}},
		{"unscoped only", EmitInput{Kind: KindBackupFail, Title: "t6", Perm: rbac.PermStacksView, HostID: "a", Unscoped: true}, []string{"admin", "viewer"}},
		{"any of hosts b and c", EmitInput{Kind: KindImageUpdate, Title: "t8", Perm: rbac.PermStacksView, AnyOf: []rbac.Resource{{HostID: "b"}, {HostID: "c"}}}, []string{"admin", "viewer", "tagged"}},
		{"any of host a and a cluster", EmitInput{Kind: KindImageUpdate, Title: "t9", Perm: rbac.PermStacksView, AnyOf: []rbac.Resource{{HostID: "a"}, {ClusterID: "k"}}}, []string{"admin", "viewer", "hostA"}},
		{"any of overrides host", EmitInput{Kind: KindImageUpdate, Title: "t10", Perm: rbac.PermStacksView, HostID: "a", AnyOf: []rbac.Resource{{ClusterID: "k"}}}, []string{"admin", "viewer"}},
		{"unscoped needs the permission", EmitInput{Kind: KindBackupFail, Title: "t7", Perm: rbac.PermSystemUpdate, Unscoped: true}, nil},
	}
	t.Run("no permission set", func(t *testing.T) {
		if _, err := svc.Emit(context.Background(), EmitInput{Kind: KindAlertFire, Title: "t1"}); !errors.Is(err, ErrNoPermission) {
			t.Fatalf("fan-out without a permission: %v, want ErrNoPermission", err)
		}
		for id := range users {
			list, err := svc.List(context.Background(), id, false, 100)
			if err != nil {
				t.Fatal(err)
			}
			if len(list) != 0 {
				t.Fatalf("%s received a refused notification", id)
			}
		}
	})
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := svc.Emit(context.Background(), tt.in); err != nil {
				t.Fatal(err)
			}
			got := map[string]bool{}
			for id := range users {
				list, err := svc.List(context.Background(), id, false, 100)
				if err != nil {
					t.Fatal(err)
				}
				for _, n := range list {
					if n.Title == tt.in.Title {
						got[id] = true
					}
				}
			}
			want := map[string]bool{}
			for _, id := range tt.want {
				want[id] = true
			}
			if len(got) != len(want) {
				t.Fatalf("recipients %v, want %v", got, want)
			}
			for id := range want {
				if !got[id] {
					t.Fatalf("recipients %v, want %v", got, want)
				}
			}
		})
	}
}
