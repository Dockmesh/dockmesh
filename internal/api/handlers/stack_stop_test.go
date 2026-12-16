package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/moby/moby/api/types/container"

	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/stacklock"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

// stopHost has containers only for the compose project named project.
type stopHost struct {
	writeOpsHost
	project string
}

func (f *stopHost) StackStatus(_ context.Context, name string) ([]compose.StatusEntry, error) {
	if name != f.project {
		return []compose.StatusEntry{}, nil
	}
	return []compose.StatusEntry{{Service: "web"}}, nil
}

func TestStopStack(t *testing.T) {
	tests := []struct {
		name, stack string
		want        int
		record      bool // a deployment record exists afterwards
	}{
		{"unknown stack", "gone", http.StatusNotFound, false},
		{"files only", "files", http.StatusNoContent, true},
		{"record only", "record", http.StatusNoContent, true},
		{"project Dockmesh doesn't manage", "foreign", http.StatusNoContent, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newScopeEnv(t)
			mgr, err := stacks.NewManager(t.TempDir(), nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = mgr.Close() })
			local := &stopHost{writeOpsHost: writeOpsHost{deployHost{recordingHost{id: "local"}}}, project: "foreign"}
			e.h.Stacks = mgr
			e.h.Hosts = host.NewFixedRegistry(local)
			e.h.Deployments = stacks.NewDeploymentStore(e.db)
			e.h.StackLocks = stacklock.New()
			e.router.Group(func(r chi.Router) {
				r.Use(middleware.NewAuth(e.h.Auth))
				r.With(middleware.RequirePerm(rbac.PermStacksDeploy)).Post("/stacks/{name}/stop", e.h.StopStack)
				r.With(middleware.RequirePerm(rbac.PermStacksView)).Get("/stacks", e.h.ListStacks)
			})
			e.user("root", "admin")
			tok := e.login("root").AccessToken
			if _, err := mgr.Create("files", "services: {web: {image: x}}\n", ""); err != nil {
				t.Fatal(err)
			}
			if err := e.h.Deployments.Set(t.Context(), "record", "local", "deployed"); err != nil {
				t.Fatal(err)
			}

			rr := e.do(http.MethodPost, "/stacks/"+tt.stack+"/stop", tok, nil)
			if rr.Code != tt.want {
				t.Fatalf("%d %s, want %d", rr.Code, rr.Body, tt.want)
			}
			if stopped := slices.Contains(local.took(), "stop "+tt.stack); stopped != (tt.want == http.StatusNoContent) {
				t.Errorf("host calls %v", local.took())
			}
			d, err := e.h.Deployments.Get(t.Context(), tt.stack)
			if err != nil || (d != nil) != tt.record {
				t.Errorf("deployment record %+v, %v, want one: %v", d, err, tt.record)
			}
			var list []struct{ Name string }
			if err := json.Unmarshal(e.do(http.MethodGet, "/stacks", tok, nil).Body.Bytes(), &list); err != nil {
				t.Fatal(err)
			}
			if listed := slices.ContainsFunc(list, func(s struct{ Name string }) bool { return s.Name == tt.stack }); listed != tt.record {
				t.Errorf("listed = %v, want %v: %v", listed, tt.record, list)
			}
		})
	}
}

// ownHost also runs a project with Dockmesh's agent.
type ownHost struct{ stopHost }

func (f *ownHost) ListContainers(context.Context, bool) ([]container.Summary, error) {
	return []container.Summary{{ID: "a", Image: ownImagePrefix + "dockmesh-agent:1", Labels: map[string]string{compose.LabelProject: f.project}}}, nil
}

// The project of Dockmesh's own containers stays admin-only when the
// request names its host, also for callers who may act on every stack.
func TestOwnProjectOnNamedHostNeedsAdmin(t *testing.T) {
	e := newScopeEnv(t)
	mgr, err := stacks.NewManager(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	local := &stopHost{writeOpsHost: writeOpsHost{deployHost{recordingHost{id: "local"}}}}
	agent := &ownHost{stopHost{writeOpsHost{deployHost{recordingHost{id: "agent1"}}}, "agentproj"}}
	e.h.Stacks = mgr
	e.h.Hosts = host.NewFixedRegistry(local, agent)
	e.h.StackLocks = stacklock.New()
	e.h.DeployHistory = stacks.NewDeployHistoryStore(e.db)
	e.router.Group(func(r chi.Router) {
		r.Use(middleware.NewAuth(e.h.Auth))
		r.Use(e.h.StackScope)
		r.With(middleware.RequirePerm(rbac.PermStacksOperate)).Post("/api/v1/stacks/{name}/stop", e.h.StopStack)
		r.With(middleware.RequirePerm(rbac.PermStacksDeploy)).Post("/api/v1/stacks/{name}/deploy", e.h.DeployStack)
		r.With(middleware.RequirePerm(rbac.PermStacksDeploy)).Post("/api/v1/stacks/{name}/services/{service}/scale", e.h.ScaleService)
		r.With(middleware.RequirePerm(rbac.PermStacksDeploy)).Post("/api/v1/stacks/{name}/services/{service}/rolling-update", e.h.RollingUpdateService)
		r.With(middleware.RequirePerm(rbac.PermStacksDeploy)).Post("/api/v1/stacks/{name}/deployments/{id}/rollback", e.h.RollbackToDeployment)
	})
	e.role("op", []rbac.Perm{rbac.PermStacksView, rbac.PermStacksOperate, rbac.PermStacksDeploy})
	e.user("op", "op")
	e.user("root", "admin")
	op, root := e.login("op").AccessToken, e.login("root").AccessToken

	for _, action := range []string{"stop", "deploy", "services/web/scale", "services/web/rolling-update", "deployments/1/rollback"} {
		rr := e.do(http.MethodPost, "/api/v1/stacks/agentproj/"+action+"?host=agent1", op, nil)
		if rr.Code != http.StatusForbidden || !strings.Contains(rr.Body.String(), "only an admin") {
			t.Errorf("%s: %d %s, want 403", action, rr.Code, rr.Body)
		}
	}
	if calls := agent.took(); len(calls) != 0 {
		t.Errorf("the agent was asked to %v", calls)
	}
	if rr := e.do(http.MethodPost, "/api/v1/stacks/agentproj/stop?host=agent1", root, nil); rr.Code != http.StatusNoContent {
		t.Errorf("admin: %d %s", rr.Code, rr.Body)
	}
}

// Out of scope stays 403 and never tells whether the stack exists.
func TestStopOutOfScopeHidesExistence(t *testing.T) {
	e := newScopeEnv(t)
	mgr, err := stacks.NewManager(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	e.h.Stacks = mgr
	e.h.Hosts = host.NewFixedRegistry(&stopHost{writeOpsHost: writeOpsHost{deployHost{recordingHost{id: "local"}}}},
		&stopHost{writeOpsHost: writeOpsHost{deployHost{recordingHost{id: "agent1"}}}})
	e.h.StackLocks = stacklock.New()
	e.router.Group(func(r chi.Router) {
		r.Use(middleware.NewAuth(e.h.Auth))
		r.Use(e.h.StackScope)
		r.With(middleware.RequirePerm(rbac.PermStacksOperate)).Post("/api/v1/stacks/{name}/stop", e.h.StopStack)
	})
	if err := e.h.Deployments.Set(t.Context(), "onagent", "agent1", "deployed"); err != nil {
		t.Fatal(err)
	}
	e.role("op-local", []rbac.Perm{rbac.PermStacksView, rbac.PermStacksOperate}, rbac.Scope{Type: rbac.ScopeHost, Host: "local"})
	e.user("op", "op-local")
	tok := e.login("op").AccessToken
	for _, path := range []string{"unknown/stop", "onagent/stop", "unknown/stop?host=agent1", "onagent/stop?host=agent1"} {
		if rr := e.do(http.MethodPost, "/api/v1/stacks/"+path, tok, nil); rr.Code != http.StatusForbidden {
			t.Errorf("%s: %d %s, want 403", path, rr.Code, rr.Body)
		}
	}
}
