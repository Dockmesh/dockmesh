package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/moby/moby/api/types/container"

	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/envfile"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

type switchCheckHost struct {
	recordingHost
	cs []container.Summary
}

func (f *switchCheckHost) ListContainers(context.Context, bool) ([]container.Summary, error) {
	return f.cs, nil
}

func classicContainer(stack, service string) container.Summary {
	return container.Summary{Labels: map[string]string{compose.LabelProject: stack, compose.LabelService: service, compose.LabelManaged: "true"}}
}

func TestCheckComposeSwitch(t *testing.T) {
	e := newScopeEnv(t)
	ctx := context.Background()
	mgr, err := stacks.NewManager(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	mgr.SetEnvReadingStore(stacks.NewEnvReadingStore(e.db))
	e.h.Stacks = mgr
	e.h.Audit = audit.NewService(e.db, "")
	for _, s := range []struct{ name, compose, env, host string }{
		{"shop", "services:\n  web:\n    image: busybox\n    mem_limit: 64m\n    deploy: {replicas: 3}\n  db:\n    image: busybox\n    use_api_socket: true\n",
			"PASSWORD=\"s3cret\"\nPLAIN=x\n", "agent1"},
		{"blog", "services:\n  app:\n    image: busybox\n", "", "agent1"},
		{"broken", "services:\n  app:\n    image: busybox:${TAG\n", "", "agent1"},
		{"local-app", "services:\n  app:\n    image: busybox\n", "", "local"},
		{"nowhere", "services:\n  app:\n    image: busybox\n", "", ""},
	} {
		if _, err := mgr.Create(s.name, s.compose, s.env); err != nil {
			t.Fatal(err)
		}
		if s.host != "" {
			if err := e.h.Deployments.Set(ctx, s.name, s.host, "deployed"); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := mgr.SetEnvReading(ctx, "shop", envfile.Legacy); err != nil {
		t.Fatal(err)
	}
	agent := &switchCheckHost{recordingHost: recordingHost{id: "agent1"}, cs: []container.Summary{
		classicContainer("shop", "web"), classicContainer("shop", "db"),
		{Labels: map[string]string{compose.LabelProject: "blog", compose.LabelService: "app", "com.docker.compose.config-hash": "h"}},
	}}
	e.h.Hosts = host.NewFixedRegistry(agent, &switchCheckHost{recordingHost: recordingHost{id: "local"}})
	e.router.Group(func(r chi.Router) {
		r.Use(middleware.NewAuth(e.h.Auth))
		r.With(middleware.RequirePerm(rbac.PermHostsView)).Get("/hosts/{id}/compose-engine/check", e.h.CheckComposeSwitch)
	})
	e.user("boss", "admin")
	scoped := []rbac.Perm{rbac.PermHostsView, rbac.PermStacksView}
	e.role("agent-viewer", scoped, rbac.Scope{Type: rbac.ScopeHost, Host: "agent1"})
	e.user("agent-viewer", "agent-viewer")
	e.role("agent-deployer", append(scoped, rbac.PermStacksDeploy), rbac.Scope{Type: rbac.ScopeHost, Host: "agent1"})
	e.user("agent-deployer", "agent-deployer")
	e.role("local-viewer", scoped, rbac.Scope{Type: rbac.ScopeHost, Host: "local"})
	e.user("local-viewer", "local-viewer")
	e.role("hosts-only", []rbac.Perm{rbac.PermHostsView}, rbac.Scope{Type: rbac.ScopeHost, Host: "agent1"})
	e.user("hosts-only", "hosts-only")

	get := func(user, id string) (int, composeSwitchAnswer) {
		t.Helper()
		rr := e.do(http.MethodGet, "/hosts/"+id+"/compose-engine/check", e.login(user).AccessToken, nil)
		var out composeSwitchAnswer
		if rr.Code == http.StatusOK {
			if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
		}
		return rr.Code, out
	}
	names := func(a composeSwitchAnswer) []string {
		var out []string
		for _, s := range a.Stacks {
			out = append(out, s.Name)
		}
		slices.Sort(out)
		return out
	}
	byName := func(a composeSwitchAnswer, name string) composeSwitchStack {
		t.Helper()
		i := slices.IndexFunc(a.Stacks, func(s composeSwitchStack) bool { return s.Name == name })
		if i < 0 {
			t.Fatalf("%s missing in %v", name, names(a))
		}
		return a.Stacks[i]
	}

	tests := []struct {
		user, id  string
		want      int
		wantNames []string
	}{
		{"boss", "agent1", http.StatusOK, []string{"blog", "broken", "shop"}},
		{"boss", "local", http.StatusOK, []string{"local-app"}},
		{"boss", "missing", http.StatusNotFound, nil},
		{"agent-viewer", "agent1", http.StatusOK, []string{"blog", "broken", "shop"}},
		{"agent-viewer", "local", http.StatusForbidden, nil},
		{"local-viewer", "agent1", http.StatusForbidden, nil},
		{"local-viewer", "local", http.StatusOK, []string{"local-app"}},
		{"hosts-only", "agent1", http.StatusOK, nil},
	}
	for _, tt := range tests {
		code, out := get(tt.user, tt.id)
		if code != tt.want || code == http.StatusOK && !slices.Equal(names(out), tt.wantNames) {
			t.Errorf("%s checks %s: %d %v, want %d %v", tt.user, tt.id, code, names(out), tt.want, tt.wantNames)
		}
	}

	_, out := get("agent-deployer", "agent1")
	shop := byName(out, "shop")
	if shop.State != switchStateClassic || shop.EnvReading != string(envfile.Legacy) || !slices.Equal(shop.EnvKeys, []string{"PASSWORD"}) || shop.EnvHidden {
		t.Errorf("shop for a deployer: %+v", shop)
	}
	if len(shop.NowApplied) != 1 || shop.NowApplied[0].Key != "mem_limit" {
		t.Errorf("shop now applied: %+v", shop.NowApplied)
	}
	if len(shop.Refused) != 1 || shop.Refused[0].Service != "db" || shop.Refused[0].Key != "use_api_socket" {
		t.Errorf("shop refused: %+v", shop.Refused)
	}
	if !slices.Equal(shop.Replicas, []compose.ReplicaCount{{Service: "web", File: 3, Running: 1}}) {
		t.Errorf("shop replicas: %+v", shop.Replicas)
	}
	if blog := byName(out, "blog"); blog.State != switchStateAdopted || blog.Error != "" {
		t.Errorf("blog: %+v", blog)
	}
	if broken := byName(out, "broken"); broken.Error == "" || broken.Error == "the stack could not be checked" {
		t.Errorf("broken for a deployer: %+v", broken)
	}

	_, out = get("agent-viewer", "agent1")
	shop = byName(out, "shop")
	if !shop.EnvHidden || len(shop.EnvKeys) != 0 {
		t.Errorf("a viewer sees the .env keys: %+v", shop)
	}
	if broken := byName(out, "broken"); broken.Error != "the stack could not be checked" {
		t.Errorf("a viewer sees the load error: %q", broken.Error)
	}
	if _, out = get("boss", "local"); byName(out, "local-app").State != switchStateNotRunning {
		t.Errorf("local-app: %+v", out.Stacks)
	}

	var audited int
	if err := e.db.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE action = ?`, audit.ActionHostComposeEngineCheck).Scan(&audited); err != nil {
		t.Fatal(err)
	}
	if audited != 8 {
		t.Errorf("%d audit entries, want one per answered check (8)", audited)
	}
	if got := agent.calls; len(got) != 0 {
		t.Errorf("the check called the host: %v", got)
	}
}
