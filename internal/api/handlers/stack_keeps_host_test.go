package handlers

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/moby/moby/api/types/container"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/gitsource"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/stacklock"
	"github.com/dockmesh/dockmesh/internal/stacks"
	"github.com/dockmesh/dockmesh/internal/templates"
)

// shopHost runs the compose project shop with one service, db.
type shopHost struct{ writeOpsHost }

func (f *shopHost) ListContainers(context.Context, bool) ([]container.Summary, error) {
	return []container.Summary{{ID: "c", Image: "x", State: container.StateRunning, Names: []string{"/shop-db-1"},
		Labels: map[string]string{compose.LabelProject: "shop", compose.LabelService: "db"}}}, nil
}

// keepsHostEnv has the server and agent1, both running project shop, and a
// user limited to agent1. It returns that user's token.
func keepsHostEnv(t *testing.T) (*authzEnv, string) {
	t.Helper()
	e := newScopeEnv(t)
	mgr, err := stacks.NewManager(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	e.h.Stacks = mgr
	e.h.Hosts = host.NewFixedRegistry(&shopHost{writeOpsHost{deployHost{recordingHost{id: "local"}}}}, &shopHost{writeOpsHost{deployHost{recordingHost{id: "agent1"}}}})
	e.h.StackLocks = stacklock.New()
	e.h.Agents = agents.NewService(e.db, nil, "", "")
	if _, err := e.db.Exec(`INSERT INTO agents (id, name, status) VALUES ('agent1', 'agent1', 'online')`); err != nil {
		t.Fatal(err)
	}
	e.h.GitSource = gitsource.New(e.db, nil, mgr, t.TempDir(), nil)
	e.router.Group(func(r chi.Router) {
		r.Use(middleware.NewAuth(e.h.Auth))
		r.Use(e.h.StackScope)
		r.With(middleware.RequirePerm(rbac.PermStacksCreate)).Post("/api/v1/stacks", e.h.CreateStack)
		r.With(middleware.RequirePerm(rbac.PermStacksAdopt)).Post("/api/v1/stacks/adopt", e.h.AdoptStack)
		r.With(middleware.RequirePerm(rbac.PermStacksDelete)).Post("/api/v1/stacks/{name}/discard", e.h.DiscardStack)
	})
	e.role("on-agent", []rbac.Perm{rbac.PermStacksView, rbac.PermStacksCreate, rbac.PermStacksDelete, rbac.PermStacksAdopt},
		rbac.Scope{Type: rbac.ScopeHost, Host: "agent1"})
	e.user("on-agent", "on-agent")
	return e, e.login("on-agent").AccessToken
}

func (e *authzEnv) wantShopHost(t *testing.T, want string) {
	t.Helper()
	if got, err := e.h.Deployments.HostOf(t.Context(), "shop"); err != nil || got != want {
		t.Errorf("the stack is on %q, %v, want %q", got, err, want)
	}
}

var shopOnAgent = map[string]any{"name": "shop", "host_id": "agent1", "compose": "services: {db: {image: y}}\n"}

func TestAdoptRecordsTheHost(t *testing.T) {
	e, tok := keepsHostEnv(t)
	if rr := e.do(http.MethodPost, "/api/v1/stacks/adopt", tok, shopOnAgent); rr.Code != http.StatusCreated {
		t.Fatalf("adopt: %d %s", rr.Code, rr.Body)
	}
	e.wantShopHost(t, "agent1")
}

func TestDiscardOnlyWithoutComposeFile(t *testing.T) {
	e, tok := keepsHostEnv(t)
	if rr := e.do(http.MethodPost, "/api/v1/stacks", tok, shopOnAgent); rr.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rr.Code, rr.Body)
	}
	if _, err := e.h.GitSource.Configure(t.Context(), "shop", gitsource.Input{RepoURL: "https://git.example.com/shop.git", Branch: "main", AutoDeploy: true}); err != nil {
		t.Fatal(err)
	}
	if rr := e.do(http.MethodPost, "/api/v1/stacks/shop/discard", tok, nil); rr.Code != http.StatusConflict {
		t.Errorf("discard with a compose file: %d %s, want 409", rr.Code, rr.Body)
	}
	e.wantShopHost(t, "agent1")
	if _, err := e.h.GitSource.Get(t.Context(), "shop"); err != nil {
		t.Errorf("git source: %v", err)
	}

	dir, err := e.h.Stacks.Dir("shop")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "compose.yaml")); err != nil {
		t.Fatal(err)
	}
	if rr := e.do(http.MethodPost, "/api/v1/stacks/shop/discard", tok, nil); rr.Code != http.StatusNoContent {
		t.Errorf("discard without one: %d %s, want 204", rr.Code, rr.Body)
	}
	e.wantShopHost(t, "")
	if _, err := e.h.GitSource.Get(t.Context(), "shop"); !errors.Is(err, gitsource.ErrNotFound) {
		t.Errorf("the git source is still there: %v", err)
	}
}

// slowBody hands out its data only after between ran.
type slowBody struct {
	data    *strings.Reader
	between func()
}

func (b *slowBody) Read(p []byte) (int, error) {
	if b.between != nil {
		b.between()
		b.between = nil
	}
	return b.data.Read(p)
}

// The body of a request arrives after the stack was deleted or discarded:
// it must not create the stack again without the host that limited the
// caller.
func TestLateBodyIsCheckedAgain(t *testing.T) {
	for _, tt := range []struct {
		name, method, path, body string
	}{
		{"git configure", http.MethodPost, "/git", `{"repo_url":"https://git.example.com/shop.git","branch":"main","auto_deploy":true}`},
		{"save", http.MethodPut, "", `{"compose":"services: {db: {image: z}}"}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e, _ := keepsHostEnv(t)
			e.router.Group(func(r chi.Router) {
				r.Use(middleware.NewAuth(e.h.Auth))
				r.Use(e.h.StackScope)
				r.With(middleware.RequirePerm(rbac.PermStacksGit)).Post("/api/v1/stacks/{name}/git", e.h.ConfigureGitSource)
				r.With(middleware.RequirePerm(rbac.PermStacksUpdate)).Put("/api/v1/stacks/{name}", e.h.UpdateStack)
			})
			e.role("edit-on-agent", []rbac.Perm{rbac.PermStacksView, rbac.PermStacksGit, rbac.PermStacksUpdate}, rbac.Scope{Type: rbac.ScopeHost, Host: "agent1"})
			e.user("edit", "edit-on-agent")
			tok := e.login("edit").AccessToken
			if _, err := e.h.Stacks.Create("shop", "services: {db: {image: y}}\n", ""); err != nil {
				t.Fatal(err)
			}
			if err := e.h.Deployments.SetTarget(t.Context(), "shop", "agent1", ""); err != nil {
				t.Fatal(err)
			}
			body := &slowBody{data: strings.NewReader(tt.body), between: func() {
				if err := e.h.finishStackDelete(t.Context(), "shop", false); err != nil {
					t.Error(err)
				}
			}}
			req := httptest.NewRequest(tt.method, "/api/v1/stacks/shop"+tt.path, body)
			req.Header.Set("Authorization", "Bearer "+tok)
			rr := httptest.NewRecorder()
			e.router.ServeHTTP(rr, req)
			if rr.Code != http.StatusForbidden {
				t.Errorf("%d %s, want 403", rr.Code, rr.Body)
			}
			if _, err := e.h.GitSource.Get(t.Context(), "shop"); !errors.Is(err, gitsource.ErrNotFound) {
				t.Errorf("git source saved: %v", err)
			}
			if e.h.Stacks.Has("shop") {
				t.Error("the stack is there again")
			}
		})
	}
}

type failingDeployHost struct{ recordingHost }

func (f *failingDeployHost) DeployStack(context.Context, string, string, string) (*compose.DeployResult, error) {
	return nil, errors.New("port is already allocated")
}

func (f *failingDeployHost) ListContainers(context.Context, bool) ([]container.Summary, error) {
	return nil, nil
}

// The files of a failed template deploy stay for another try.
func TestFailedTemplateDeployKeepsTheHost(t *testing.T) {
	e, _ := keepsHostEnv(t)
	e.h.Hosts = host.NewFixedRegistry(&failingDeployHost{recordingHost{id: "agent1"}})
	e.h.Templates = templates.New(e.db)
	tpl, err := e.h.Templates.Create(t.Context(), templates.Input{Slug: "tiny", Name: "Tiny", Compose: "services:\n  db:\n    image: y\n"})
	if err != nil {
		t.Fatal(err)
	}
	e.router.Group(func(r chi.Router) {
		r.Use(middleware.NewAuth(e.h.Auth))
		r.With(middleware.RequirePerm(rbac.PermStacksDeploy)).Post("/templates/{id}/deploy", e.h.DeployTemplate)
	})
	e.role("deploy-on-agent", []rbac.Perm{rbac.PermStacksView, rbac.PermStacksDeploy}, rbac.Scope{Type: rbac.ScopeHost, Host: "agent1"})
	e.user("dep", "deploy-on-agent")
	rr := e.do(http.MethodPost, "/templates/"+strconv.FormatInt(tpl.ID, 10)+"/deploy", e.login("dep").AccessToken,
		map[string]any{"stack_name": "shop", "host_id": "agent1"})
	if rr.Code < 400 || !e.h.Stacks.Has("shop") {
		t.Fatalf("deploy: %d %s, files kept: %v", rr.Code, rr.Body, e.h.Stacks.Has("shop"))
	}
	e.wantShopHost(t, "agent1")
}
