package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"github.com/go-chi/chi/v5"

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
