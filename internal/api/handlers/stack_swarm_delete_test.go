package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/stacklock"
)

// newClusterStackEnv has the stack web deployed to cluster c1.
func newClusterStackEnv(t *testing.T) *swarmDeployEnv {
	t.Helper()
	e := newSwarmDeployEnv(t)
	e.h.Audit = audit.NewService(e.db, "")
	e.router.Group(func(r chi.Router) {
		r.Use(middleware.NewAuth(e.h.Auth))
		r.Use(e.h.StackScope)
		r.With(middleware.RequirePerm(rbac.PermStacksDelete)).Delete("/api/v1/stacks/{name}", e.h.DeleteStack)
		r.With(middleware.RequirePerm(rbac.PermStacksDelete)).Get("/api/v1/stacks/{name}/cleanup-preview", e.h.CleanupPreview)
	})
	if _, err := e.mgr.Create("web", webStack, "TOKEN=s3cret\n"); err != nil {
		t.Fatal(err)
	}
	if code, _, body := e.deploy("root", "web", e.planHash(t, "web")); code != http.StatusOK {
		t.Fatalf("deploy %d: %s", code, body)
	}
	return e
}

func (e *swarmDeployEnv) exists(t *testing.T) (files, row bool) {
	t.Helper()
	d, err := e.h.Deployments.Get(context.Background(), "web")
	if err != nil {
		t.Fatal(err)
	}
	return e.mgr.Has("web"), d != nil
}

func TestDeleteClusterStack(t *testing.T) {
	e := newClusterStackEnv(t)
	e.fake.extra = []agents.SwarmService{
		{Name: "web_cli", Stack: "web"},
		{Name: "other_web", Stack: "other", SpecHash: "x"},
	}
	e.fake.extraNets = []agents.SwarmNetwork{{Name: "other_default", Stack: "other", Dockmesh: true}}
	token := e.login("root").AccessToken

	var plan, done swarmStackRemoval
	rr := e.do(http.MethodGet, "/api/v1/stacks/web/cleanup-preview", token, nil)
	if err := json.Unmarshal(rr.Body.Bytes(), &plan); err != nil || rr.Code != http.StatusOK {
		t.Fatalf("preview %d: %s", rr.Code, rr.Body)
	}
	if !slices.Equal(plan.Services, []string{"web_db", "web_web"}) || !slices.Equal(plan.Networks, []string{"web_default"}) ||
		!slices.Equal(plan.Kept, []string{"web_cli"}) || plan.ClusterID != "c1" {
		t.Fatalf("plan %+v", plan)
	}
	if len(e.fake.removes) != 0 {
		t.Fatal("the preview removed something")
	}

	rr = e.do(http.MethodDelete, "/api/v1/stacks/web", token, nil)
	if err := json.Unmarshal(rr.Body.Bytes(), &done); err != nil || rr.Code != http.StatusOK {
		t.Fatalf("delete %d: %s", rr.Code, rr.Body)
	}
	if len(e.fake.removes) != 1 || !slices.Equal(e.fake.removes[0].Services, plan.Services) || !slices.Equal(e.fake.removes[0].Networks, plan.Networks) {
		t.Fatalf("removes %+v", e.fake.removes)
	}
	if files, row := e.exists(t); files || row {
		t.Errorf("after the delete: files %v, deployment %v", files, row)
	}
	for action, want := range map[string]int{audit.ActionStackDelete: 1, audit.ActionSwarmServiceRemove: 2, audit.ActionSwarmNetworkRemove: 1} {
		var n int
		if err := e.db.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE action = ?`, action).Scan(&n); err != nil || n != want {
			t.Errorf("%d audit entries %s, want %d (%v)", n, action, want, err)
		}
	}
}

func TestDeleteClusterStackLeftovers(t *testing.T) {
	tests := []struct {
		name    string
		prepare func(t *testing.T, e *swarmDeployEnv)
		want    int
		removes int
	}{
		{name: "removed with docker stack rm before", want: http.StatusOK,
			prepare: func(_ *testing.T, e *swarmDeployEnv) { e.fake.applied = false }},
		{name: "stack files gone", want: http.StatusOK, removes: 1,
			prepare: func(t *testing.T, e *swarmDeployEnv) {
				if err := e.mgr.Delete(context.Background(), "web"); err != nil {
					t.Fatal(err)
				}
			}},
		{name: "cluster deleted in Dockmesh", want: http.StatusOK,
			prepare: func(t *testing.T, e *swarmDeployEnv) {
				if _, err := e.db.Exec(`DELETE FROM clusters WHERE id = 'c1'`); err != nil {
					t.Fatal(err)
				}
			}},
		{name: "network in use", want: http.StatusBadGateway, removes: 1,
			prepare: func(_ *testing.T, e *swarmDeployEnv) { e.fake.stuck = map[string]bool{"web_default": true} }},
		{name: "no answer from the manager", want: http.StatusBadGateway, removes: 1,
			prepare: func(_ *testing.T, e *swarmDeployEnv) { e.fake.removeErr = host.ErrSwarmWriteUnknown }},
		{name: "manager refuses", want: http.StatusConflict, removes: 1,
			prepare: func(_ *testing.T, e *swarmDeployEnv) {
				e.fake.removeErr = fmt.Errorf("%w: not created by Dockmesh", agents.ErrSwarmWriteRefused)
			}},
		{name: "manager offline", want: http.StatusServiceUnavailable, removes: 1,
			prepare: func(_ *testing.T, e *swarmDeployEnv) { e.fake.removeErr = host.ErrAgentOffline }},
		{name: "agent can't tell what Dockmesh created", want: http.StatusServiceUnavailable,
			prepare: func(_ *testing.T, e *swarmDeployEnv) {
				e.fake.applied = false
				e.fake.extra = []agents.SwarmService{{Name: "web_web", Stack: "web"}}
				e.fake.old = map[string]bool{"local": true}
			}},
		{name: "cluster only partly readable", want: http.StatusServiceUnavailable,
			prepare: func(_ *testing.T, e *swarmDeployEnv) { e.fake.truncated = true }},
		{name: "no verified manager", want: http.StatusServiceUnavailable,
			prepare: func(t *testing.T, e *swarmDeployEnv) {
				if _, err := e.db.Exec(`DELETE FROM cluster_memberships`); err != nil {
					t.Fatal(err)
				}
			}},
		{name: "deploy running", want: http.StatusConflict,
			prepare: func(t *testing.T, e *swarmDeployEnv) {
				release, err := e.h.StackLocks.TryLock(stacklock.TargetKey("web"), stacklock.OpDeploy)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(release)
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newClusterStackEnv(t)
			tt.prepare(t, e)
			files, _ := e.exists(t)
			rr := e.do(http.MethodDelete, "/api/v1/stacks/web?volumes=true&images=true&stop=true", e.login("root").AccessToken, nil)
			if rr.Code != tt.want {
				t.Fatalf("%d, want %d: %s", rr.Code, tt.want, rr.Body)
			}
			if len(e.fake.removes) != tt.removes {
				t.Errorf("%d removes, want %d", len(e.fake.removes), tt.removes)
			}
			deleted := tt.want == http.StatusOK
			if f, row := e.exists(t); f != (files && !deleted) || row == deleted {
				t.Errorf("files %v, deployment %v after %d", f, row, rr.Code)
			}
		})
	}
}

func TestDeleteClusterStackScope(t *testing.T) {
	e := newClusterStackEnv(t)
	del, view := []rbac.Perm{rbac.PermStacksView, rbac.PermStacksDelete}, []rbac.Perm{rbac.PermStacksView, rbac.PermStacksDeploy}
	users := []struct {
		role  string
		perms []rbac.Perm
		scope rbac.Scope
		ok    bool
	}{
		{"deploy-c1", view, rbac.Scope{Type: rbac.ScopeCluster, Host: "c1"}, false},
		{"del-local", del, rbac.Scope{Type: rbac.ScopeHost, Host: "local"}, false},
		{"del-c2", del, rbac.Scope{Type: rbac.ScopeCluster, Host: "c2"}, false},
		{"del-other", del, rbac.Scope{Type: rbac.ScopeStack, Host: "c1", Value: "other"}, false},
		{"del-web-local", del, rbac.Scope{Type: rbac.ScopeStack, Host: "local", Value: "web"}, false},
		{"del-web-c1", del, rbac.Scope{Type: rbac.ScopeStack, Host: "c1", Value: "web"}, true},
		{"del-c1", del, rbac.Scope{Type: rbac.ScopeCluster, Host: "c1"}, true},
	}
	for _, u := range users {
		e.role(u.role, u.perms, u.scope)
		e.user("u-"+u.role, u.role)
		token := e.login("u-" + u.role).AccessToken
		want := http.StatusForbidden
		if u.ok {
			want = http.StatusOK
		}
		if rr := e.do(http.MethodGet, "/api/v1/stacks/web/cleanup-preview", token, nil); rr.Code != want {
			t.Errorf("%s preview: %d, want %d: %s", u.role, rr.Code, want, rr.Body)
		}
		if u.ok && u.role != "del-c1" {
			continue
		}
		if rr := e.do(http.MethodDelete, "/api/v1/stacks/web", token, nil); rr.Code != want {
			t.Errorf("%s delete: %d, want %d: %s", u.role, rr.Code, want, strings.TrimSpace(rr.Body.String()))
		}
	}
}
