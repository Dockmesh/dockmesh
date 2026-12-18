package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	composeapi "github.com/docker/compose/v5/pkg/api"
	"github.com/go-chi/chi/v5"
	"github.com/moby/moby/api/types/container"

	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

// halfReplacedHost runs stack shop with three web replicas, two of them
// created at newSince or later, and a hook container.
type halfReplacedHost struct {
	writeOpsHost
	newSince int64
}

func (f *halfReplacedHost) ListContainers(context.Context, bool) ([]container.Summary, error) {
	replica := func(id, name string, created int64) container.Summary {
		return container.Summary{ID: id, Names: []string{"/" + name}, Created: created, State: container.StateRunning,
			Labels: map[string]string{compose.LabelProject: "shop", compose.LabelService: "web"}}
	}
	hook := replica("h", "shop-web-1-pre_start", f.newSince)
	hook.Labels[composeapi.HookIndexLabel] = "0"
	return []container.Summary{
		replica("a", "shop-web-1", f.newSince+1),
		replica("b", "shop-web-2", f.newSince),
		replica("c", "shop-web-3", f.newSince-600),
		hook,
		{ID: "o", Labels: map[string]string{compose.LabelProject: "other", compose.LabelService: "web"}, Created: f.newSince + 1},
	}, nil
}

func TestStackUnfinished(t *testing.T) {
	e := newScopeEnv(t)
	mgr, err := stacks.NewManager(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	e.h.Stacks = mgr
	if _, err := mgr.Create("shop", "services: {web: {image: y}}\n", ""); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := e.h.Deployments.Set(ctx, "shop", "agent1", "deployed"); err != nil {
		t.Fatal(err)
	}
	e.h.DeployHistory = stacks.NewHistoryStore(e.db)
	good, err := e.h.DeployHistory.Record(ctx, "shop", "agent1", "services: {web: {image: y}}\n", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.h.DeployHistory.Record(ctx, "shop", "local", "services: {web: {image: y}}\n", "", "", nil); err != nil {
		t.Fatal(err)
	}
	// The history has a resolution of seconds.
	time.Sleep(1100 * time.Millisecond)
	e.h.Unfinished = stacks.NewUnfinishedStore(e.db)
	start := time.Now().Unix()
	agent := &halfReplacedHost{writeOpsHost{deployHost{recordingHost{id: "agent1"}}}, start}
	e.h.Hosts = host.NewFixedRegistry(agent, &halfReplacedHost{writeOpsHost{deployHost{recordingHost{id: "local"}}}, start})
	e.router.Group(func(r chi.Router) {
		r.Use(middleware.NewAuth(e.h.Auth))
		r.Use(e.h.StackScope)
		r.With(middleware.RequirePerm(rbac.PermStacksView)).Get("/api/v1/stacks/{name}/unfinished", e.h.StackUnfinished)
	})
	e.role("on-agent", []rbac.Perm{rbac.PermStacksView, rbac.PermStacksDeploy}, rbac.Scope{Type: rbac.ScopeHost, Host: "agent1"})
	e.user("on-agent", "on-agent")
	e.role("stack-viewer", []rbac.Perm{rbac.PermStacksView}, rbac.Scope{Type: rbac.ScopeHost, Host: "agent1"})
	e.user("stack-viewer", "stack-viewer")
	e.role("on-server", []rbac.Perm{rbac.PermStacksView}, rbac.Scope{Type: rbac.ScopeHost, Host: "local"})
	e.user("on-server", "on-server")
	onAgent, onServer := e.login("on-agent").AccessToken, e.login("on-server").AccessToken

	get := func(tok string) (int, unfinishedAnswer) {
		t.Helper()
		rr := e.do(http.MethodGet, "/api/v1/stacks/shop/unfinished?host=agent1", tok, nil)
		var out unfinishedAnswer
		if rr.Code == http.StatusOK {
			if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
		}
		return rr.Code, out
	}
	if code, out := get(onAgent); code != http.StatusOK || out.Unfinished != nil {
		t.Fatalf("nothing recorded: %d %+v", code, out)
	}

	e.h.Unfinished.Begin(ctx, "agent1", "shop", stacks.OpRollingUpdate)(errors.New("replica 3 did not become ready"))
	u, err := e.h.Unfinished.Get(ctx, "agent1", "shop")
	if err != nil || u == nil {
		t.Fatal(u, err)
	}
	agent.newSince = u.StartedAt.Unix()
	code, out := get(onAgent)
	if code != http.StatusOK || out.Unfinished == nil || out.Unfinished.Op != stacks.OpRollingUpdate || out.Unfinished.Error == "" {
		t.Fatalf("after a failed rolling update: %d %+v", code, out)
	}
	if out.Replaced != 2 || out.Total != 3 {
		t.Errorf("replaced %d of %d, want 2 of 3", out.Replaced, out.Total)
	}
	if out.RollbackTo == nil || *out.RollbackTo != good {
		t.Errorf("rollback_to %v, want %d (the last deploy on agent1)", out.RollbackTo, good)
	}

	if out.Unfinished.Error != "replica 3 did not become ready" {
		t.Errorf("a deployer gets error %q, want the operation's", out.Unfinished.Error)
	}
	if code, out := get(e.login("stack-viewer").AccessToken); code != http.StatusOK || out.Unfinished == nil || out.Unfinished.Error != "the operation failed" {
		t.Errorf("a viewer: %d %+v, want the record without the error text", code, out.Unfinished)
	}

	if code, _ := get(onServer); code != http.StatusForbidden && code != http.StatusNotFound {
		t.Errorf("a user limited to the server: %d, want 403 or 404", code)
	}
}
