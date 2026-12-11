package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"

	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

// summaryHost runs a container of stack web, one of stack other and one
// outside any stack, all on network shared.
type summaryHost struct {
	host.Host
}

func (summaryHost) ID() string   { return "local" }
func (summaryHost) Name() string { return "local" }

func (summaryHost) ListContainers(context.Context, bool) ([]container.Summary, error) {
	member := func(id, project, state string) container.Summary {
		c := container.Summary{ID: id, Names: []string{"/" + id}, State: container.ContainerState(state), Status: state,
			NetworkSettings: &container.NetworkSettingsSummary{Networks: map[string]*network.EndpointSettings{"shared": {NetworkID: "shared"}}}}
		if project != "" {
			c.Labels = map[string]string{"com.docker.compose.project": project, "com.docker.compose.service": "app"}
		}
		return c
	}
	return []container.Summary{
		member("web-app-1", "web", "running"),
		member("other-app-1", "other", "exited"),
		member("loose", "", "running"),
	}, nil
}

func (summaryHost) ListNetworks(context.Context) ([]network.Inspect, error) {
	return []network.Inspect{{Network: network.Network{ID: "shared", Name: "web_default", Labels: map[string]string{"com.docker.compose.project": "web"}}}}, nil
}

func (summaryHost) InspectNetwork(context.Context, string) (network.Inspect, error) {
	return network.Inspect{
		Network: network.Network{ID: "shared", Name: "web_default", Labels: map[string]string{"com.docker.compose.project": "web"}},
		Containers: map[string]network.EndpointResource{
			"web-app-1": {Name: "web-app-1"}, "other-app-1": {Name: "other-app-1"}, "loose": {Name: "loose"},
		},
	}, nil
}

// A user limited to one stack sees only that stack's containers in the
// summary and as network members; host and global assignments see all.
func TestContainerViewsFollowStackScope(t *testing.T) {
	e := newScopeEnv(t)
	e.h.Hosts = host.NewFixedRegistry(summaryHost{})
	e.router.Group(func(r chi.Router) {
		r.Use(middleware.NewAuth(e.h.Auth))
		r.With(middleware.RequirePerm(rbac.PermContainersView)).Get("/containers/summary", e.h.ContainerSummaryEndpoint)
		r.With(middleware.RequirePerm(rbac.PermNetworksView)).Get("/networks", e.h.ListNetworks)
		r.With(middleware.RequirePerm(rbac.PermNetworksView)).Get("/networks/{id}", e.h.InspectNetwork)
	})
	e.role("stack-viewer", []rbac.Perm{rbac.PermContainersView, rbac.PermNetworksView}, rbac.Scope{Type: rbac.ScopeStack, Host: "local", Value: "web"})
	e.role("host-viewer", []rbac.Perm{rbac.PermContainersView, rbac.PermNetworksView}, rbac.Scope{Type: rbac.ScopeHost, Host: "local"})
	e.user("everything", "viewer")
	e.user("stack", "stack-viewer")
	e.user("onhost", "host-viewer")

	tests := []struct {
		user           string
		total, running int
		stacks         string
		members        string
	}{
		{"everything", 3, 2, "other,web", "loose,other-app-1,web-app-1"},
		{"onhost", 3, 2, "other,web", "loose,other-app-1,web-app-1"},
		{"stack", 1, 1, "web", "web-app-1"},
	}
	for _, tt := range tests {
		t.Run(tt.user, func(t *testing.T) {
			token := e.login(tt.user).AccessToken
			for _, q := range []string{"local", "all"} {
				rr := e.do(http.MethodGet, "/containers/summary?host="+q, token, nil)
				if rr.Code != http.StatusOK {
					t.Fatalf("summary host=%s: %d %s", q, rr.Code, rr.Body)
				}
				var s ContainerSummary
				if err := json.Unmarshal(rr.Body.Bytes(), &s); err != nil {
					t.Fatal(err)
				}
				var names []string
				for n := range s.ByStack {
					names = append(names, n)
				}
				slices.Sort(names)
				if s.Total != tt.total || s.Running != tt.running || strings.Join(names, ",") != tt.stacks {
					t.Errorf("summary host=%s: total %d running %d stacks %v, want %d %d %s", q, s.Total, s.Running, names, tt.total, tt.running, tt.stacks)
				}
			}

			rr := e.do(http.MethodGet, "/networks?host=local", token, nil)
			if rr.Code != http.StatusOK {
				t.Fatalf("networks: %d %s", rr.Code, rr.Body)
			}
			var nets []network.Inspect
			if err := json.Unmarshal(rr.Body.Bytes(), &nets); err != nil {
				t.Fatal(err)
			}
			if len(nets) != 1 {
				t.Fatalf("networks = %d, want 1", len(nets))
			}
			if got := memberNames(nets[0]); got != tt.members {
				t.Errorf("list members %q, want %q", got, tt.members)
			}

			rr = e.do(http.MethodGet, "/networks/shared?host=local", token, nil)
			if rr.Code != http.StatusOK {
				t.Fatalf("inspect: %d %s", rr.Code, rr.Body)
			}
			var n network.Inspect
			if err := json.Unmarshal(rr.Body.Bytes(), &n); err != nil {
				t.Fatal(err)
			}
			if got := memberNames(n); got != tt.members {
				t.Errorf("inspect members %q, want %q", got, tt.members)
			}
		})
	}
}

func memberNames(n network.Inspect) string {
	var names []string
	for _, c := range n.Containers {
		names = append(names, c.Name)
	}
	slices.Sort(names)
	return strings.Join(names, ",")
}

// Stacks the caller can't view are counted but never named in a stack's
// dependencies or in the 409 that refuses to stop it.
func TestStackDependenciesFollowScope(t *testing.T) {
	e := newScopeEnv(t)
	ctx := context.Background()
	e.h.Dependencies = stacks.NewDependencyStore(e.db)
	for _, name := range []string{"web", "billing", "shop"} {
		if err := e.h.Deployments.Set(ctx, name, "local", "running"); err != nil {
			t.Fatal(err)
		}
	}
	for _, dep := range []string{"billing", "shop"} {
		if err := e.h.Dependencies.Set(ctx, dep, []string{"web"}); err != nil {
			t.Fatal(err)
		}
	}
	e.router.Group(func(r chi.Router) {
		r.Use(middleware.NewAuth(e.h.Auth))
		r.Use(e.h.StackScope)
		r.With(middleware.RequirePerm(rbac.PermStacksDeploy)).Get("/api/v1/stacks/{name}/dependencies", e.h.GetStackDependencies)
		r.With(middleware.RequirePerm(rbac.PermStacksDeploy)).Put("/api/v1/stacks/{name}/dependencies", e.h.SetStackDependencies)
	})
	e.role("web-viewer", []rbac.Perm{rbac.PermStacksView, rbac.PermStacksDeploy}, rbac.Scope{Type: rbac.ScopeStack, Host: "local", Value: "web"},
		rbac.Scope{Type: rbac.ScopeStack, Host: "local", Value: "shop"})
	e.user("everything", "admin")
	e.user("scoped", "web-viewer")

	for _, tt := range []struct{ user, want string }{{"everything", "billing,shop"}, {"scoped", "shop"}} {
		rr := e.do(http.MethodGet, "/api/v1/stacks/web/dependencies", e.login(tt.user).AccessToken, nil)
		if rr.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", tt.user, rr.Code, rr.Body)
		}
		var body struct{ Dependents []string }
		if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		slices.Sort(body.Dependents)
		if got := strings.Join(body.Dependents, ","); got != tt.want {
			t.Errorf("%s: dependents %q, want %q", tt.user, got, tt.want)
		}
	}

	// Saving what the scoped user was shown keeps the edge they can't see.
	if err := e.h.Deployments.Set(ctx, "ledger", "local", "running"); err != nil {
		t.Fatal(err)
	}
	if err := e.h.Dependencies.Set(ctx, "web", []string{"ledger"}); err != nil {
		t.Fatal(err)
	}
	if rr := e.do(http.MethodPut, "/api/v1/stacks/web/dependencies", e.login("scoped").AccessToken, map[string]any{"depends_on": []string{}}); rr.Code != http.StatusOK {
		t.Fatalf("put: %d %s", rr.Code, rr.Body)
	}
	if got, _ := e.h.Dependencies.Get(ctx, "web"); !slices.Equal(got, []string{"ledger"}) {
		t.Errorf("web depends on %v after the scoped save, want [ledger]", got)
	}

	req := httptest.NewRequest(http.MethodPost, "/stop", nil)
	req.Header.Set("Authorization", "Bearer "+e.login("scoped").AccessToken)
	rr := httptest.NewRecorder()
	e.router.Group(func(r chi.Router) {
		r.Use(middleware.NewAuth(e.h.Auth))
		r.Post("/stop", func(w http.ResponseWriter, r *http.Request) {
			e.h.dependentsConflict(w, r, "stack has live dependents", []string{"billing", "shop"}, "")
		})
	})
	e.router.ServeHTTP(rr, req)
	if rr.Code != http.StatusConflict || strings.Contains(rr.Body.String(), "billing") || !strings.Contains(rr.Body.String(), "1 stack(s) you can't view") {
		t.Errorf("409 = %d %s", rr.Code, rr.Body)
	}
}
