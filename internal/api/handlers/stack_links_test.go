package handlers

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/moby/moby/api/types/container"

	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/audit"
	composepkg "github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/migration"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/stacklock"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

// emptyHost runs no containers at all.
type emptyHost struct{ recordingHost }

func (*emptyHost) DeployStack(_ context.Context, name, _, _ string) (*composepkg.DeployResult, error) {
	return &composepkg.DeployResult{Stack: name}, nil
}

func (*emptyHost) StackStatus(context.Context, string) ([]composepkg.StatusEntry, error) {
	return nil, nil
}

func (*emptyHost) ListContainers(context.Context, bool) ([]container.Summary, error) {
	return nil, nil
}

// The page, a save and a deploy of a stack whose .env is a link into
// another stack's folder give nothing of its content away. Only someone who
// may deploy the stack and read the other one's environment lifts that.
func TestStackLinksNeedTheOtherStacksReader(t *testing.T) {
	const secret = "of-the-other-stack"
	e := newScopeEnv(t)
	mgr, err := stacks.NewManager(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	mgr.SetSumStore(stacks.NewSumStore(e.db))
	local := &emptyHost{recordingHost{id: "local"}}
	e.h.Stacks = mgr
	e.h.Hosts = host.NewFixedRegistry(local)
	e.h.StackLocks = stacklock.New()
	e.h.Audit = audit.NewService(e.db, "")
	e.h.Migrations = migration.NewService(e.db, e.h.Hosts, mgr, e.h.Deployments)
	e.router.Group(func(r chi.Router) {
		r.Use(middleware.NewAuth(e.h.Auth))
		r.With(middleware.RequirePerm(rbac.PermStacksView)).Get("/s/{name}", e.h.GetStack)
		r.With(middleware.RequirePerm(rbac.PermStacksUpdate)).Put("/s/{name}", e.h.UpdateStack)
		r.With(middleware.RequirePerm(rbac.PermStacksDeploy)).Post("/s/{name}/deploy", e.h.DeployStack)
		r.With(middleware.RequirePerm(rbac.PermStacksDeploy)).Post("/s/{name}/links/confirm", e.h.ConfirmStackLinks)
	})
	const compose = "services:\n  web:\n    image: x\n"
	for name, env := range map[string]string{"app": "A=1\n", "other": "TOKEN=" + secret + "\n"} {
		if _, err := mgr.Create(name, compose, env); err != nil {
			t.Fatal(err)
		}
		if err := e.h.Deployments.Set(context.Background(), name, "local", "deployed"); err != nil {
			t.Fatal(err)
		}
	}
	dir, err := mgr.Dir("app")
	if err != nil {
		t.Fatal(err)
	}
	env := filepath.Join(dir, ".env")
	link := func(target string) {
		t.Helper()
		if err := os.Remove(env); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, env); err != nil {
			t.Fatal(err)
		}
	}
	link("../other/.env")

	perms := []rbac.Perm{rbac.PermStacksView, rbac.PermStacksUpdate, rbac.PermStacksDeploy}
	e.role("app-deployer", perms, rbac.Scope{Type: rbac.ScopeStack, Value: "app"})
	e.role("other-reader", []rbac.Perm{rbac.PermStacksView, rbac.PermContainersEnv}, rbac.Scope{Type: rbac.ScopeStack, Value: "other"})
	e.role("nothing", nil)
	login := func(user string, roles ...string) string {
		t.Helper()
		id := e.user(user, "nothing").ID
		for _, role := range roles {
			for _, scope := range e.roleScopes[role] {
				if _, err := e.h.Roles.AddAssignment(context.Background(), rbac.Assignment{UserID: id, Role: role, Scope: scope}); err != nil {
					t.Fatal(err)
				}
			}
		}
		return e.login(user).AccessToken
	}
	deployer, reader, both := login("dep", "app-deployer"), login("read", "other-reader"), login("both", "app-deployer", "other-reader")

	do := func(method, path, tok string, body any, want int) *httptest.ResponseRecorder {
		t.Helper()
		rr := e.do(method, path, tok, body)
		if rr.Code != want {
			t.Fatalf("%s %s: status %d, want %d: %s", method, path, rr.Code, want, rr.Body)
		}
		return rr
	}
	hidden := func(rr *httptest.ResponseRecorder) *httptest.ResponseRecorder {
		t.Helper()
		if strings.Contains(rr.Body.String(), secret) {
			t.Fatalf("the answer holds the other stack's value: %s", rr.Body)
		}
		return rr
	}

	var d stacks.Detail
	if err := json.Unmarshal(hidden(do("GET", "/s/app", deployer, nil, 200)).Body.Bytes(), &d); err != nil {
		t.Fatal(err)
	}
	if d.Compose != compose || len(d.HeldLinks) != 1 || d.HeldLinks[0].Stack != "other" || d.HeldLinksToken == "" {
		t.Fatalf("stack page: %+v", d)
	}
	for _, rr := range []*httptest.ResponseRecorder{
		do("PUT", "/s/app", deployer, map[string]any{"compose": compose, "env": "B=1\n"}, 409),
		do("POST", "/s/app/deploy", deployer, nil, 409),
	} {
		var a struct {
			Code  string        `json:"code"`
			Links []stacks.Link `json:"links"`
			Token string        `json:"confirm_token"`
		}
		if err := json.Unmarshal(hidden(rr).Body.Bytes(), &a); err != nil || a.Code != "stack_links_held" || len(a.Links) != 1 || a.Token != d.HeldLinksToken {
			t.Errorf("answer %s (%v)", rr.Body, err)
		}
	}
	// The deploy confirmation of changed files doesn't cover the link.
	hidden(do("POST", "/s/app/deploy?confirm_external=1", both, nil, 409))

	confirm := map[string]string{"confirm_token": d.HeldLinksToken}
	do("POST", "/s/app/links/confirm", deployer, confirm, 403)
	do("POST", "/s/app/links/confirm", reader, confirm, 403)
	hidden(do("POST", "/s/app/links/confirm", both, map[string]string{"confirm_token": "x"}, 409))
	hidden(do("GET", "/s/app", deployer, nil, 200))

	do("POST", "/s/app/links/confirm", both, confirm, 204)
	if rr := do("GET", "/s/app", both, nil, 200); !strings.Contains(rr.Body.String(), secret) {
		t.Errorf("the confirmed link isn't used: %s", rr.Body)
	}
	do("POST", "/s/app/deploy", deployer, nil, 200)

	// A link elsewhere is named in the question of the deploy.
	shared := filepath.Join(t.TempDir(), "shared.env")
	writeOutside(t, filepath.Dir(shared), "shared.env", "S=1\n")
	link(shared)
	rr := do("POST", "/s/app/deploy", deployer, nil, 409)
	if !strings.Contains(rr.Body.String(), shared) {
		t.Errorf("target missing: %s", rr.Body)
	} else {
		do("POST", "/s/app/deploy?confirm_external=1", deployer, nil, 200)
	}

	// So is a path the containers mount.
	if err := os.Remove(env); err != nil {
		t.Fatal(err)
	}
	writeOutside(t, dir, ".env", "")
	writeOutside(t, dir, "compose.yaml", compose+"    volumes: [\"./conf:/conf\"]\n")
	if err := os.Symlink(filepath.Dir(shared), filepath.Join(dir, "conf")); err != nil {
		t.Fatal(err)
	}
	rr = do("POST", "/s/app/deploy", deployer, nil, 409)
	if !strings.Contains(rr.Body.String(), `"file":"conf","target":"`+filepath.Dir(shared)) {
		t.Errorf("mounted link missing: %s", rr.Body)
	} else {
		do("POST", "/s/app/deploy?confirm_external=1", deployer, nil, 200)
	}
	do("POST", "/s/app/deploy", deployer, nil, 200)
}
