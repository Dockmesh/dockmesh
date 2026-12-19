package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"testing"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/hosttags"
	"github.com/dockmesh/dockmesh/internal/proxy"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/go-chi/chi/v5"
)

// A container target needs the host to be an agent host and the caller to
// see that container; a route whose target the caller can't see can't be
// changed, toggled or removed by them either.
func TestProxyContainerTargetScope(t *testing.T) {
	e := newAuthzEnv(t)
	ctx := context.Background()
	for _, id := range []string{"agent-prod", "agent-dev"} {
		if _, err := e.db.ExecContext(ctx, `INSERT INTO agents (id, name, status) VALUES (?, ?, 'online')`, id, id); err != nil {
			t.Fatal(err)
		}
	}
	tags := hosttags.New(e.db)
	if err := tags.Load(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := tags.Set(ctx, "agent-prod", []string{"prod"}); err != nil {
		t.Fatal(err)
	}
	e.h.HostTags = tags
	e.h.Agents = agents.NewService(e.db, nil, "http://dockmesh.test", "wss://dockmesh.test/connect")
	e.h.Audit = audit.NewService(e.db, "")
	e.h.Proxy = proxy.NewService(e.db, nil, false)
	e.router.Group(func(r chi.Router) {
		r.Use(middleware.NewAuth(e.h.Auth))
		r.With(middleware.RequirePerm(rbac.PermProxyCreate)).Post("/proxy/routes", e.h.CreateProxyRoute)
		r.With(middleware.RequirePerm(rbac.PermProxyUpdate)).Put("/proxy/routes/{id}", e.h.UpdateProxyRoute)
		r.With(middleware.RequirePerm(rbac.PermProxyUpdate)).Patch("/proxy/routes/{id}/enabled", e.h.SetProxyRouteEnabled)
		r.With(middleware.RequirePerm(rbac.PermProxyDelete)).Delete("/proxy/routes/{id}", e.h.DeleteProxyRoute)
	})
	e.role("proxyop", []rbac.Perm{rbac.PermProxyView, rbac.PermProxyCreate, rbac.PermProxyUpdate, rbac.PermProxyDelete})
	e.role("prodview", []rbac.Perm{rbac.PermContainersView}, rbac.Scope{Type: rbac.ScopeHostTag, Value: "prod"})
	e.user("boss", "admin")
	e.user("proxyonly", "proxyop")
	op := e.user("prodop", "proxyop")
	if _, err := e.h.Roles.AddAssignment(ctx, rbac.Assignment{UserID: op.ID, Role: "prodview", Scope: rbac.Scope{Type: rbac.ScopeHostTag, Value: "prod"}}); err != nil {
		t.Fatal(err)
	}
	boss := e.login("boss").AccessToken
	prod := e.login("prodop").AccessToken
	proxyOnly := e.login("proxyonly").AccessToken

	create := func(tok, host, upstream string) (int, int64) {
		rr := e.do(http.MethodPost, "/proxy/routes", tok, map[string]any{"host": host, "upstream": upstream, "tls_mode": "none"})
		var r proxy.Route
		_ = json.Unmarshal(rr.Body.Bytes(), &r)
		return rr.Code, r.ID
	}

	tests := []struct {
		name, tok, host, upstream string
		want                      int
	}{
		{"host outside the caller's scope", prod, "dev.example.com", "container:agent-dev/web:80", http.StatusForbidden},
		{"no container access at all", proxyOnly, "p.example.com", "container:agent-prod/web:80", http.StatusForbidden},
		{"address target needs no container access", proxyOnly, "a.example.com", "10.0.0.9:80", http.StatusCreated},
		{"unknown host", boss, "x.example.com", "container:nope/web:80", http.StatusBadRequest},
		{"server-local container", boss, "y.example.com", "container:local/web:80", http.StatusBadRequest},
		{"malformed", boss, "z.example.com", "container:agent-dev/web", http.StatusBadRequest},
		{"host in the caller's scope", prod, "prod.example.com", "container:agent-prod/web:80", http.StatusCreated},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if code, _ := create(tt.tok, tt.host, tt.upstream); code != tt.want {
				t.Fatalf("status %d, want %d", code, tt.want)
			}
		})
	}

	code, id := create(boss, "dev.example.com", "container:agent-dev/web:80")
	if code != http.StatusCreated {
		t.Fatalf("admin create: %d", code)
	}
	path := "/proxy/routes/" + strconv.FormatInt(id, 10)
	for _, c := range []struct {
		method, path string
		body         any
	}{
		{http.MethodPut, path, map[string]any{"upstream": "10.0.0.9:80", "tls_mode": "none"}},
		{http.MethodPatch, path + "/enabled", map[string]any{"enabled": false}},
		{http.MethodDelete, path, nil},
	} {
		if rr := e.do(c.method, c.path, prod, c.body); rr.Code != http.StatusForbidden {
			t.Errorf("%s %s by a caller outside the target's scope: %d %s", c.method, c.path, rr.Code, rr.Body)
		}
	}
	r, err := e.h.Proxy.GetRoute(ctx, id)
	if err != nil || r.Target == nil || r.Target.HostID != "agent-dev" {
		t.Fatalf("route after refused changes: %+v, %v", r, err)
	}
	if rr := e.do(http.MethodDelete, path, boss, nil); rr.Code != http.StatusNoContent {
		t.Fatalf("admin delete: %d %s", rr.Code, rr.Body)
	}
}
