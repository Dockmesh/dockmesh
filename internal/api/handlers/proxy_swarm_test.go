package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/proxy"
	"github.com/dockmesh/dockmesh/internal/rbac"
)

// A Swarm target needs the service to exist and the caller to see it:
// stacks.view on its stack for a stack service, containers.view on the
// cluster for a service without a stack. The same holds for changing,
// toggling and removing a route that points at one.
func TestProxySwarmTargetScope(t *testing.T) {
	e := newSwarmDeployEnv(t)
	ctx := context.Background()
	e.fake.extra = []agents.SwarmService{
		{ID: "s1", Name: "app_web", Stack: "app", Mode: "replicated", Ports: []agents.SwarmPort{{Protocol: "tcp", TargetPort: 80}, {Protocol: "udp", TargetPort: 53}}},
		{ID: "s2", Name: "solo", Mode: "replicated", Ports: []agents.SwarmPort{{Protocol: "tcp", TargetPort: 8080, PublishedPort: 30080}}},
		{ID: "s3", Name: "other_db", Stack: "other", Mode: "replicated"},
	}
	e.h.Audit = audit.NewService(e.db, "")
	e.h.Proxy = proxy.NewService(e.db, nil, false)
	e.router.Group(func(r chi.Router) {
		r.Use(middleware.NewAuth(e.h.Auth))
		r.With(middleware.RequirePerm(rbac.PermProxyView)).Get("/proxy/clusters/{id}/services", e.h.ListProxySwarmServices)
		r.With(middleware.RequirePerm(rbac.PermProxyCreate)).Post("/proxy/routes", e.h.CreateProxyRoute)
		r.With(middleware.RequirePerm(rbac.PermProxyUpdate)).Put("/proxy/routes/{id}", e.h.UpdateProxyRoute)
		r.With(middleware.RequirePerm(rbac.PermProxyUpdate)).Patch("/proxy/routes/{id}/enabled", e.h.SetProxyRouteEnabled)
		r.With(middleware.RequirePerm(rbac.PermProxyDelete)).Delete("/proxy/routes/{id}", e.h.DeleteProxyRoute)
	})
	e.role("proxyop", []rbac.Perm{rbac.PermProxyView, rbac.PermProxyCreate, rbac.PermProxyUpdate, rbac.PermProxyDelete})
	e.role("appview", []rbac.Perm{rbac.PermStacksView}, rbac.Scope{Type: rbac.ScopeStack, Host: "c1", Value: "app"})
	e.role("clusterview", []rbac.Perm{rbac.PermContainersView}, rbac.Scope{Type: rbac.ScopeCluster, Host: "c1"})
	e.role("anywhereview", []rbac.Perm{rbac.PermStacksView}, rbac.Scope{Type: rbac.ScopeStack, Value: "app"})
	e.user("boss", "admin")
	e.user("proxyonly", "proxyop")
	for _, u := range []struct{ name, role string }{{"appop", "appview"}, {"clusterop", "clusterview"}, {"anywhereop", "anywhereview"}} {
		op := e.user(u.name, "proxyop")
		if _, err := e.h.Roles.AddAssignment(ctx, rbac.Assignment{UserID: op.ID, Role: u.role, Scope: e.roleScopes[u.role][0]}); err != nil {
			t.Fatal(err)
		}
	}
	tok := map[string]string{}
	for _, u := range []string{"boss", "proxyonly", "appop", "clusterop", "anywhereop"} {
		tok[u] = e.login(u).AccessToken
	}

	list := func(user string) []string {
		rr := e.do(http.MethodGet, "/proxy/clusters/c1/services", tok[user], nil)
		if rr.Code != http.StatusOK {
			t.Fatalf("%s list: %d %s", user, rr.Code, rr.Body)
		}
		var out struct {
			Services []proxySwarmService `json:"services"`
		}
		_ = json.Unmarshal(rr.Body.Bytes(), &out)
		var names []string
		for _, s := range out.Services {
			names = append(names, s.Name+":"+strings.Trim(jsonOf(s.Ports), "[]"))
		}
		return names
	}
	for user, want := range map[string]string{
		"boss":      "app_web:80 other_db: solo:8080",
		"appop":     "app_web:80",
		"clusterop": "solo:8080",
	} {
		if got := strings.Join(list(user), " "); got != want {
			t.Errorf("%s sees %q, want %q", user, got, want)
		}
	}
	if rr := e.do(http.MethodGet, "/proxy/clusters/nope/services", tok["boss"], nil); rr.Code != http.StatusNotFound {
		t.Errorf("unknown cluster: %d", rr.Code)
	}
	// Without any access to the cluster the answer never depends on what
	// the cluster holds.
	for _, path := range []string{"/proxy/clusters/c1/services", "/proxy/clusters/nope/services"} {
		if rr := e.do(http.MethodGet, path, tok["proxyonly"], nil); rr.Code != http.StatusForbidden {
			t.Errorf("%s without cluster access: %d", path, rr.Code)
		}
	}
	// A stack scope without a host reaches stack app on any cluster, but
	// learns nothing about a cluster that can't be read.
	if got := strings.Join(list("anywhereop"), " "); got != "app_web:80" {
		t.Errorf("anywhereop sees %q", got)
	}
	if rr := e.do(http.MethodGet, "/proxy/clusters/nope/services", tok["anywhereop"], nil); rr.Code != http.StatusForbidden {
		t.Errorf("unknown cluster for a stack scope without a host: %d %s", rr.Code, rr.Body)
	}

	create := func(user, host, upstream string, opts any) (int, int64, string) {
		body := map[string]any{"host": host, "upstream": upstream, "tls_mode": "none"}
		if opts != nil {
			body["options"] = opts
		}
		rr := e.do(http.MethodPost, "/proxy/routes", tok[user], body)
		var r proxy.Route
		_ = json.Unmarshal(rr.Body.Bytes(), &r)
		return rr.Code, r.ID, rr.Body.String()
	}
	for _, tt := range []struct {
		name, user, host, upstream string
		opts                       any
		want                       int
	}{
		{"stack service without stacks.view", "clusterop", "a.example.com", "swarm:c1/app_web:80", nil, http.StatusForbidden},
		{"service without a stack and no cluster access", "appop", "b.example.com", "swarm:c1/solo:8080", nil, http.StatusForbidden},
		{"service of another stack", "appop", "c.example.com", "swarm:c1/other_db:5432", nil, http.StatusForbidden},
		{"no access at all", "proxyonly", "d.example.com", "swarm:c1/app_web:80", nil, http.StatusForbidden},
		{"unknown service, no access", "proxyonly", "d2.example.com", "swarm:c1/app_gone:80", nil, http.StatusForbidden},
		{"unknown service, stack access only", "appop", "d3.example.com", "swarm:c1/app_gone:80", nil, http.StatusForbidden},
		{"unknown service", "boss", "e.example.com", "swarm:c1/app_gone:80", nil, http.StatusBadRequest},
		{"unknown cluster", "boss", "f.example.com", "swarm:nope/app_web:80", nil, http.StatusBadRequest},
		{"unknown cluster, no access", "clusterop", "f2.example.com", "swarm:nope/app_web:80", nil, http.StatusForbidden},
		{"malformed", "boss", "g.example.com", "swarm:c1/app_web", nil, http.StatusBadRequest},
		{"lb policy", "boss", "h.example.com", "swarm:c1/app_web:80", map[string]any{"routing": map[string]any{"lb_policy": "client_ip_hash"}}, http.StatusBadRequest},
		{"extra upstreams", "boss", "i.example.com", "swarm:c1/app_web:80", map[string]any{"routing": map[string]any{"extra_upstreams": []string{"10.0.0.9:80"}}}, http.StatusBadRequest},
		{"stack service with stacks.view", "appop", "app.example.com", "swarm:c1/app_web:80", nil, http.StatusCreated},
		{"service without a stack with containers.view on the cluster", "clusterop", "solo.example.com", "swarm:c1/solo:8080", nil, http.StatusCreated},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if code, _, body := create(tt.user, tt.host, tt.upstream, tt.opts); code != tt.want {
				t.Fatalf("status %d, want %d: %s", code, tt.want, body)
			}
		})
	}

	code, id, body := create("boss", "web.example.com", "swarm:c1/app_web:80", nil)
	if code != http.StatusCreated {
		t.Fatalf("admin create: %d %s", code, body)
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
		if rr := e.do(c.method, c.path, tok["clusterop"], c.body); rr.Code != http.StatusForbidden {
			t.Errorf("%s %s by a caller who can't see the stack: %d %s", c.method, c.path, rr.Code, rr.Body)
		}
	}
	r, err := e.h.Proxy.GetRoute(ctx, id)
	if err != nil || r.Swarm == nil || r.Swarm.Service != "app_web" {
		t.Fatalf("route after refused changes: %+v, %v", r, err)
	}

	// Once the service is gone its stack is unknown: only containers.view
	// on the whole cluster may still remove the route.
	e.fake.mu.Lock()
	e.fake.extra = e.fake.extra[1:]
	e.fake.mu.Unlock()
	if rr := e.do(http.MethodDelete, path, tok["appop"], nil); rr.Code != http.StatusForbidden {
		t.Fatalf("delete of a route to a removed service by a stack viewer: %d %s", rr.Code, rr.Body)
	}
	if rr := e.do(http.MethodDelete, path, tok["clusterop"], nil); rr.Code != http.StatusNoContent {
		t.Fatalf("delete of a route to a removed service by a cluster viewer: %d %s", rr.Code, rr.Body)
	}
}

func jsonOf(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
