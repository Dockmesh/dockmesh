package handlers

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/hosttags"
	"github.com/dockmesh/dockmesh/internal/rbac"
)

func TestSetHostComposeEngine(t *testing.T) {
	e := newAuthzEnv(t)
	ctx := t.Context()
	for _, id := range []string{"agent-prod", "agent-dev"} {
		if _, err := e.db.ExecContext(ctx, `INSERT INTO agents (id, name, status) VALUES (?, ?, 'offline')`, id, id); err != nil {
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
	engines, err := host.LoadEngines(ctx, e.db)
	if err != nil {
		t.Fatal(err)
	}
	e.h.HostTags = tags
	e.h.Audit = audit.NewService(e.db, "")
	e.h.Agents = agents.NewService(e.db, nil, "http://dockmesh.test", "")
	e.h.Hosts = host.NewRegistry(nil, e.h.Agents)
	e.h.Hosts.SetEngines(engines)
	e.router.Group(func(r chi.Router) {
		r.Use(middleware.NewAuth(e.h.Auth))
		r.With(middleware.RequirePerm(rbac.PermHostsUpdate)).Put("/hosts/{id}/compose-engine", e.h.SetHostComposeEngine)
		r.With(middleware.RequirePerm(rbac.PermHostsView)).Get("/hosts", e.h.ListHosts)
	})
	e.user("boss", "admin")
	e.user("ops", "operator")
	e.user("view", "viewer")
	prod := e.user("prodadmin", "admin")
	e.scopeUser(prod.ID, "prod")

	tests := []struct {
		user, id, engine string
		want             int
	}{
		{"boss", "local", "classic", http.StatusOK},
		{"boss", "agent-dev", "classic", http.StatusOK},
		{"boss", "agent-dev", "podman", http.StatusBadRequest},
		{"boss", "agent-dev", "", http.StatusBadRequest},
		{"boss", "missing", "classic", http.StatusNotFound},
		{"boss", "*", "classic", http.StatusNotFound},
		{"prodadmin", "agent-prod", "classic", http.StatusOK},
		{"prodadmin", "agent-dev", "compose", http.StatusForbidden},
		{"prodadmin", "local", "compose", http.StatusForbidden},
		{"ops", "local", "compose", http.StatusForbidden},
		{"view", "local", "compose", http.StatusForbidden},
	}
	for _, tt := range tests {
		rr := e.do(http.MethodPut, "/hosts/"+tt.id+"/compose-engine", e.login(tt.user).AccessToken, map[string]string{"engine": tt.engine})
		if rr.Code != tt.want {
			t.Errorf("%s sets %s to %q: %d %s, want %d", tt.user, tt.id, tt.engine, rr.Code, rr.Body, tt.want)
		}
	}
	for id, want := range map[string]string{"local": "classic", "agent-dev": "classic", "agent-prod": "classic", "new-host": "compose"} {
		if got := engines.Get(id); string(got) != want {
			t.Errorf("%s uses %s, want %s", id, got, want)
		}
	}
	var audited int
	if err := e.db.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE action = ?`, audit.ActionHostComposeEngine).Scan(&audited); err != nil {
		t.Fatal(err)
	}
	if audited != 3 {
		t.Errorf("%d audit entries, want one per change (3)", audited)
	}

	if rr := e.do(http.MethodPut, "/hosts/agent-dev/compose-engine", e.login("boss").AccessToken, map[string]string{"engine": "compose"}); rr.Code != http.StatusOK {
		t.Fatal(rr.Body)
	}
	rr := e.do(http.MethodGet, "/hosts", e.login("boss").AccessToken, nil)
	var list []host.Info
	if err := json.Unmarshal(rr.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(list, func(h host.Info) bool { return h.ID == "agent-dev" })
	if i < 0 {
		t.Fatal("agent-dev is not listed")
	}
	if h := list[i]; h.ComposeEngine == nil || h.ComposeEngine.Setting != "compose" || h.ComposeEngine.Active != "classic" || h.ComposeEngine.Issue != host.EngineIssueAgentOffline {
		t.Errorf("agent-dev: %+v", h.ComposeEngine)
	}
}
