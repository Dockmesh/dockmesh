package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

// The stacks list says which stacks were left without a host at the
// upgrade and why, with host names; a stack that has a host doesn't carry
// it, and callers scoped to some hosts don't see those stacks at all.
func TestListStacksHostless(t *testing.T) {
	ctx := context.Background()
	e := newScopeEnv(t)
	mgr, err := stacks.NewManager(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	e.h.Stacks = mgr
	e.h.Hosts = host.NewFixedRegistry(&deployHost{recordingHost{id: "local"}})
	e.router.Group(func(r chi.Router) {
		r.Use(middleware.NewAuth(e.h.Auth))
		r.With(middleware.RequirePerm(rbac.PermStacksView)).Get("/stacks", e.h.ListStacks)
	})
	for _, n := range []string{"shop", "wiki", "blog"} {
		if _, err := mgr.Create(n, "services: {web: {image: x}}\n", ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.h.Deployments.Set(ctx, "blog", "local", "deployed"); err != nil {
		t.Fatal(err)
	}
	if err := e.h.Deployments.MarkUnrecordedHosts(ctx, mgr); err != nil {
		t.Fatal(err)
	}
	listing := stacks.HostListing{Complete: true, Containers: []stacks.ContainerInfo{
		{HostID: "local", Labels: map[string]string{"com.docker.compose.project": "wiki", "dockmesh.managed": "true"}},
		{HostID: "agent-1", Labels: map[string]string{"com.docker.compose.project": "wiki", "dockmesh.managed": "true"}},
	}}
	if _, err := e.h.Deployments.RecordUnrecordedHosts(ctx, mgr, listing); err != nil {
		t.Fatal(err)
	}

	list := func(user string) map[string]*stackHostless {
		t.Helper()
		rr := e.do(http.MethodGet, "/stacks", e.login(user).AccessToken, nil)
		if rr.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", user, rr.Code, rr.Body)
		}
		var out []struct {
			Name     string         `json:"name"`
			Hostless *stackHostless `json:"hostless"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		m := map[string]*stackHostless{}
		for _, s := range out {
			m[s.Name] = s.Hostless
		}
		return m
	}

	e.user("root", "admin")
	got := list("root")
	if got["blog"] != nil {
		t.Errorf("blog has a host but is listed as without: %+v", got["blog"])
	}
	if h := got["shop"]; h == nil || h.Reason != stacks.HostlessNoHost || len(h.Hosts) != 0 {
		t.Errorf("shop: %+v", h)
	}
	if h := got["wiki"]; h == nil || h.Reason != stacks.HostlessSeveralHosts || len(h.Hosts) != 2 ||
		h.Hosts[0] != (hostName{ID: "agent-1", Name: "agent-1"}) || h.Hosts[1] != (hostName{ID: "local", Name: "Local"}) {
		t.Errorf("wiki: %+v", h)
	}

	// A stack scope on any host covers the stack but no host, so the
	// reason is shown without the hosts.
	e.role("wiki-viewer", []rbac.Perm{rbac.PermStacksView}, rbac.Scope{Type: rbac.ScopeStack, Value: "wiki"})
	e.user("wiki-only", "wiki-viewer")
	if got := list("wiki-only"); len(got) != 1 || got["wiki"] == nil || got["wiki"].Reason != stacks.HostlessSeveralHosts || len(got["wiki"].Hosts) != 0 {
		t.Errorf("stack-scoped caller: %+v", got)
	}

	tagged := e.user("tagged", "viewer")
	e.scopeUser(tagged.ID, "prod")
	if got := list("tagged"); len(got) != 0 {
		t.Errorf("caller scoped to tagged hosts sees %v", got)
	}
}
