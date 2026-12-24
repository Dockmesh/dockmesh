package handlers

import (
	"context"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	dockerspec "github.com/moby/docker-image-spec/specs-go/v1"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/migration"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/stacklock"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

// projectHost runs one compose project, with image.
type projectHost struct {
	writeOpsHost
	project, image string
	// labels are further labels of the container, imageLabels its image's.
	labels, imageLabels map[string]string
}

func (f *projectHost) ListContainers(context.Context, bool) ([]container.Summary, error) {
	if f.project == "" {
		return nil, nil
	}
	return []container.Summary{{ID: "c", Image: f.image, Labels: map[string]string{compose.LabelProject: f.project}}}, nil
}

func (f *projectHost) StackStatus(_ context.Context, name string) ([]compose.StatusEntry, error) {
	if name != f.project {
		return []compose.StatusEntry{}, nil
	}
	return []compose.StatusEntry{{Service: "db"}}, nil
}

func (f *projectHost) CleanupStack(_ context.Context, name string, _ compose.CleanupOpts) (*compose.CleanupResult, error) {
	f.record("cleanup " + name)
	return &compose.CleanupResult{}, nil
}

func (f *projectHost) CleanupPreview(_ context.Context, name string) (*compose.CleanupPlan, error) {
	f.record("preview " + name)
	return &compose.CleanupPlan{}, nil
}

func (f *projectHost) InspectContainer(_ context.Context, id string) (container.InspectResponse, error) {
	labels := map[string]string{compose.LabelProject: f.project, compose.LabelService: "db"}
	maps.Copy(labels, f.labels)
	return container.InspectResponse{
		ID:         id,
		Name:       "/" + f.project + "-db-1",
		HostConfig: &container.HostConfig{},
		Config: &container.Config{
			Image:  f.image,
			Env:    []string{"WHERE=" + f.id},
			Labels: labels,
		},
	}, nil
}

func (f *projectHost) InspectImage(context.Context, string) (image.InspectResponse, error) {
	return image.InspectResponse{Config: &dockerspec.DockerOCIImageConfig{ImageConfig: ocispec.ImageConfig{Labels: f.imageLabels}}}, nil
}

func targetHostEnv(t *testing.T, local, agent *projectHost, names ...string) *authzEnv {
	t.Helper()
	e := newScopeEnv(t)
	mgr, err := stacks.NewManager(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	local.id, agent.id = "local", "agent1"
	e.h.Stacks = mgr
	e.h.Hosts = host.NewFixedRegistry(local, agent)
	e.h.StackLocks = stacklock.New()
	e.h.DeployHistory = stacks.NewHistoryStore(e.db)
	e.h.Dependencies = stacks.NewDependencyStore(e.db)
	e.h.Migrations = migration.NewService(e.db, e.h.Hosts, mgr, e.h.Deployments)
	e.router.Group(func(r chi.Router) {
		r.Use(middleware.NewAuth(e.h.Auth))
		r.Use(e.h.StackScope)
		r.With(middleware.RequirePerm(rbac.PermStacksDelete)).Delete("/api/v1/stacks/{name}", e.h.DeleteStack)
		r.With(middleware.RequirePerm(rbac.PermStacksDelete)).Get("/api/v1/stacks/{name}/cleanup-preview", e.h.CleanupPreview)
		r.With(middleware.RequirePerm(rbac.PermStacksOperate)).Post("/api/v1/stacks/{name}/stop", e.h.StopStack)
		r.With(middleware.RequirePerm(rbac.PermStacksDeploy)).Post("/api/v1/stacks/{name}/deploy", e.h.DeployStack)
		r.With(middleware.RequirePerm(rbac.PermStacksDeploy)).Post("/api/v1/stacks/{name}/services/{service}/scale", e.h.ScaleService)
		r.With(middleware.RequirePerm(rbac.PermStacksDeploy)).Post("/api/v1/stacks/{name}/services/{service}/rolling-update", e.h.RollingUpdateService)
		r.With(middleware.RequirePerm(rbac.PermStacksDeploy)).Post("/api/v1/stacks/{name}/deployments/{id}/rollback", e.h.RollbackToDeployment)
		r.With(middleware.RequirePerm(rbac.PermStacksMigrate)).Post("/api/v1/stacks/{name}/migrate", e.h.InitiateMigration)
		r.With(middleware.RequirePerm(rbac.PermStacksCreate)).Post("/api/v1/stacks", e.h.CreateStack)
		r.With(middleware.RequirePerm(rbac.PermStacksUpdate)).Post("/api/v1/stacks/{name}/recover", e.h.RecoverStack)
	})
	for _, n := range names {
		if _, err := mgr.Create(n, "services: {web: {image: x}}\n", ""); err != nil {
			t.Fatal(err)
		}
	}
	return e
}

// A stack created for an agent but never deployed is cleaned up there, not
// on the server, where the same name can be someone else's project.
func TestDeleteCleansUpOnTheStacksHost(t *testing.T) {
	local, agent := &projectHost{project: "shop", image: "postgres"}, &projectHost{}
	e := targetHostEnv(t, local, agent, "shop")
	if err := e.h.Deployments.SetTarget(t.Context(), "shop", "agent1", ""); err != nil {
		t.Fatal(err)
	}
	e.role("del", []rbac.Perm{rbac.PermStacksView, rbac.PermStacksDelete}, rbac.Scope{Type: rbac.ScopeHost, Host: "agent1"})
	e.user("del", "del")
	tok := e.login("del").AccessToken
	if rr := e.do(http.MethodGet, "/api/v1/stacks/shop/cleanup-preview", tok, nil); rr.Code != http.StatusOK {
		t.Errorf("preview: %d %s", rr.Code, rr.Body)
	}
	if rr := e.do(http.MethodDelete, "/api/v1/stacks/shop?stop=true&volumes=true", tok, nil); rr.Code != http.StatusOK {
		t.Errorf("delete: %d %s", rr.Code, rr.Body)
	}
	if calls := local.took(); len(calls) != 0 {
		t.Errorf("the server was asked to %v", calls)
	}
	if calls := agent.took(); !slices.Equal(calls, []string{"preview shop", "stop shop", "cleanup shop"}) {
		t.Errorf("agent calls = %v", calls)
	}
}

// Recover writes the environment of running containers into the stack, so
// it must read them from the stack's host only, also when that is offline.
func TestRecoverReadsTheStacksHost(t *testing.T) {
	for _, tt := range []struct {
		name     string
		deployed string
		onAgent  string
		want     int
	}{
		{"created for the agent, runs there", "", "shop", http.StatusOK},
		{"created for the agent, runs nowhere", "", "", http.StatusNotFound},
		{"deployed on an offline agent", "agent2", "", http.StatusServiceUnavailable},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := targetHostEnv(t, &projectHost{project: "shop", image: "postgres"}, &projectHost{project: tt.onAgent, image: "postgres"}, "shop")
			if err := e.h.Deployments.SetTarget(t.Context(), "shop", "agent1", ""); err != nil {
				t.Fatal(err)
			}
			scope := "agent1"
			if tt.deployed != "" {
				scope = tt.deployed
				if err := e.h.Deployments.Set(t.Context(), "shop", tt.deployed, "deployed"); err != nil {
					t.Fatal(err)
				}
			}
			e.role("up", []rbac.Perm{rbac.PermStacksView, rbac.PermStacksUpdate}, rbac.Scope{Type: rbac.ScopeHost, Host: scope})
			e.user("up", "up")
			rr := e.do(http.MethodPost, "/api/v1/stacks/shop/recover", e.login("up").AccessToken, nil)
			if rr.Code != tt.want || strings.Contains(rr.Body.String(), "WHERE=local") || strings.Contains(rr.Body.String(), "WHERE: local") {
				t.Errorf("%d %s, want %d without the server's environment", rr.Code, rr.Body, tt.want)
			}
			if tt.want == http.StatusOK && !strings.Contains(rr.Body.String(), "WHERE: agent1") && !strings.Contains(rr.Body.String(), "WHERE=agent1") {
				t.Errorf("the agent's environment is missing: %s", rr.Body)
			}
		})
	}
}

// Only a tunnel label set on the container itself reaches the recovered
// file; the answer names one that is the image's.
func TestRecoverKeepsOwnTunnelLabel(t *testing.T) {
	for _, tt := range []struct {
		name        string
		imageLabels map[string]string
		kept        bool
	}{
		{"set on the container", nil, true},
		{"from the image", map[string]string{"dockmesh.tunnel": "true"}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			agent := &projectHost{project: "shop", image: "postgres", labels: map[string]string{"dockmesh.tunnel": "true"}, imageLabels: tt.imageLabels}
			e := targetHostEnv(t, &projectHost{}, agent, "shop")
			if err := e.h.Deployments.SetTarget(t.Context(), "shop", "agent1", ""); err != nil {
				t.Fatal(err)
			}
			e.user("root", "admin")
			rr := e.do(http.MethodPost, "/api/v1/stacks/shop/recover", e.login("root").AccessToken, nil)
			if rr.Code != http.StatusOK {
				t.Fatalf("%d %s", rr.Code, rr.Body)
			}
			d, err := e.h.Stacks.Get("shop")
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Contains(d.Compose, `dockmesh.tunnel: "true"`); got != tt.kept {
				t.Errorf("label in the file = %v, want %v:\n%s", got, tt.kept, d.Compose)
			}
			if named := strings.Contains(rr.Body.String(), "the image has the same label"); named == tt.kept {
				t.Errorf("label named in the warnings = %v: %s", named, rr.Body)
			}
		})
	}
}

// The project of Dockmesh's own containers stays admin-only on a host the
// request names, also for callers who may act on every stack.
func TestOwnProjectOnNamedHostNeedsAdmin(t *testing.T) {
	const own = host.OwnImagePrefix + "dockmesh-agent:1"
	body := map[string]any{"target_host_id": "agent1"}
	tests := []struct {
		name, path string
		body       any
	}{
		{"stop", "/stacks/agentproj/stop?host=agent1", nil},
		{"deploy", "/stacks/agentproj/deploy?host=agent1", nil},
		{"scale", "/stacks/agentproj/services/web/scale?host=agent1", nil},
		{"rolling update", "/stacks/agentproj/services/web/rolling-update?host=agent1", nil},
		{"rollback", "/stacks/agentproj/deployments/1/rollback?host=agent1", nil},
		{"dependency", "/stacks/front/deploy?host=agent1", nil},
		{"migrate there", "/stacks/agentproj/migrate", body},
		{"create", "/stacks", map[string]any{"name": "other", "compose": "services: {web: {image: x}}\n", "host_id": "local"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			agent := &projectHost{project: "agentproj", image: own}
			e := targetHostEnv(t, &projectHost{project: "other", image: own}, agent, "agentproj", "front")
			if err := e.h.Dependencies.Set(t.Context(), "front", []string{"agentproj"}); err != nil {
				t.Fatal(err)
			}
			e.role("op", []rbac.Perm{rbac.PermStacksView, rbac.PermStacksOperate, rbac.PermStacksDeploy, rbac.PermStacksCreate, rbac.PermStacksMigrate})
			e.user("op", "op")
			rr := e.do(http.MethodPost, "/api/v1"+tt.path, e.login("op").AccessToken, tt.body)
			if rr.Code != http.StatusForbidden || !strings.Contains(rr.Body.String(), "only an admin") {
				t.Errorf("%d %s, want 403", rr.Code, rr.Body)
			}
			if calls := agent.took(); len(calls) != 0 {
				t.Errorf("the agent was asked to %v", calls)
			}
		})
	}

	agent := &projectHost{project: "agentproj", image: own}
	e := targetHostEnv(t, &projectHost{}, agent)
	e.user("root", "admin")
	if rr := e.do(http.MethodPost, "/api/v1/stacks/agentproj/stop?host=agent1", e.login("root").AccessToken, nil); rr.Code != http.StatusNoContent {
		t.Errorf("admin: %d %s", rr.Code, rr.Body)
	}
}
