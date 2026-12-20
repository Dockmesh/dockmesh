package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/rbac"
)

// objSwarm is fakeSwarm with a manager's secrets and configs.
type objSwarm struct {
	*fakeSwarm
	omu      sync.Mutex
	objects  agents.SwarmObjectsResp
	contents map[string][]byte
	reads    []string
	err      error
}

func (f *objSwarm) SwarmObjects(context.Context, string) (agents.SwarmObjectsResp, error) {
	f.omu.Lock()
	defer f.omu.Unlock()
	return f.objects, f.err
}

func (f *objSwarm) SwarmConfigContent(_ context.Context, _ string, id string) (agents.SwarmConfigContentResp, error) {
	f.omu.Lock()
	defer f.omu.Unlock()
	f.reads = append(f.reads, id)
	for _, c := range f.objects.Configs {
		if c.ID == id {
			return agents.SwarmConfigContentResp{ID: id, Name: c.Name, Data: f.contents[id]}, nil
		}
	}
	return agents.SwarmConfigContentResp{}, agents.ErrSwarmObjectNotFound
}

func objID(c byte) string { return strings.Repeat(string(c), 25) }

func newObjEnv(t *testing.T) (*swarmDeployEnv, *objSwarm) {
	t.Helper()
	e := newSwarmDeployEnv(t)
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	api := agents.SwarmObjectUse{ServiceID: "svc1", Service: "sec_api", Stack: "sec", Current: true, Target: "db_pw"}
	f := &objSwarm{fakeSwarm: e.fake, objects: agents.SwarmObjectsResp{
		Secrets: []agents.SwarmObject{
			{ID: objID('a'), Name: "shared_token", Labels: map[string]string{"team": "ops"}, CreatedAt: t0,
				UsedBy: []agents.SwarmObjectUse{api, {ServiceID: "svc2", Service: "sec_web", Stack: "sec", Previous: true}}},
			{ID: objID('b'), Name: "sec_db_pw_11111111", CreatedAt: t0, Labels: map[string]string{
				agents.LabelStackNamespace: "sec", agents.LabelDockmeshObject: "stack", agents.LabelDockmeshKey: "db_pw"}},
			{ID: objID('c'), Name: "sec_db_pw_22222222", CreatedAt: t0.Add(time.Hour), UsedBy: []agents.SwarmObjectUse{api}, Labels: map[string]string{
				agents.LabelStackNamespace: "sec", agents.LabelDockmeshObject: "stack", agents.LabelDockmeshKey: "db_pw"}},
		},
		Configs: []agents.SwarmObject{
			{ID: objID('d'), Name: "app.conf", Labels: map[string]string{"team": "ops"}, CreatedAt: t0},
			{ID: objID('e'), Name: "blob", CreatedAt: t0},
		},
	}, contents: map[string][]byte{objID('d'): []byte("listen 80\n"), objID('e'): {0xff, 0x00, 0x01}}}
	e.h.Hosts = host.NewFixedRegistry(&memberHost{id: "local"})
	e.h.SwarmOps = f
	e.h.Audit = audit.NewService(e.db, "")
	e.router.Group(func(r chi.Router) {
		r.Use(middleware.NewAuth(e.h.Auth))
		r.Use(e.h.ClusterScope)
		r.With(middleware.RequirePerm(rbac.PermSecretsView)).Get("/api/v1/clusters/{id}/secrets", e.h.ClusterSecrets)
		r.With(middleware.RequirePerm(rbac.PermSecretsView)).Get("/api/v1/clusters/{id}/secrets/{name}", e.h.ClusterSecret)
		r.With(middleware.RequirePerm(rbac.PermConfigsView)).Get("/api/v1/clusters/{id}/configs", e.h.ClusterConfigs)
		r.With(middleware.RequirePerm(rbac.PermConfigsView)).Get("/api/v1/clusters/{id}/configs/{name}", e.h.ClusterConfig)
		r.With(middleware.RequirePerm(rbac.PermConfigsRead)).Get("/api/v1/clusters/{id}/configs/{name}/content", e.h.ClusterConfigContent)
	})
	return e, f
}

func (e *swarmDeployEnv) getJSON(user, path string, out any) (int, string) {
	rr := e.do(http.MethodGet, path, e.login(user).AccessToken, nil)
	if out != nil {
		_ = json.Unmarshal(rr.Body.Bytes(), out)
	}
	return rr.Code, rr.Body.String()
}

func TestClusterSecretsList(t *testing.T) {
	e, _ := newObjEnv(t)
	var out clusterObjectsResponse
	if code, body := e.getJSON("root", "/api/v1/clusters/c1/secrets", &out); code != http.StatusOK {
		t.Fatalf("%d: %s", code, body)
	}
	if out.ReadHost != "local" || len(out.Objects) != 3 {
		t.Fatalf("%+v", out)
	}
	ext, stack := out.Objects[0], out.Objects[2]
	if ext.Kind != agents.ObjectKindExternal || ext.Managed || ext.Key != "" || len(ext.UsedBy) != 2 {
		t.Errorf("external %+v", ext)
	}
	if ext.Labels != nil {
		t.Errorf("secret labels shown: %v", ext.Labels)
	}
	if stack.Kind != agents.ObjectKindStack || !stack.Managed || stack.Stack != "sec" || stack.Key != "db_pw" {
		t.Errorf("stack secret %+v", stack)
	}
	var cfg clusterObjectsResponse
	if code, body := e.getJSON("root", "/api/v1/clusters/c1/configs", &cfg); code != http.StatusOK || len(cfg.Objects) != 2 {
		t.Fatalf("%d: %s", code, body)
	}
	if cfg.Objects[0].Labels["team"] != "ops" {
		t.Errorf("config labels %v", cfg.Objects[0].Labels)
	}
}

// Consumers and stack names need stacks.view on the cluster; without it
// only their number is shown.
func TestClusterSecretsHideConsumers(t *testing.T) {
	e, _ := newObjEnv(t)
	c1 := rbac.Scope{Type: rbac.ScopeCluster, Host: "c1"}
	e.role("names-only", []rbac.Perm{rbac.PermSecretsView, rbac.PermConfigsView}, c1)
	e.user("ops", "names-only")
	var out clusterObjectsResponse
	if code, body := e.getJSON("ops", "/api/v1/clusters/c1/secrets", &out); code != http.StatusOK {
		t.Fatalf("%d: %s", code, body)
	}
	for _, o := range out.Objects {
		if len(o.UsedBy) != 0 || o.Stack != "" {
			t.Errorf("%s shows consumers %+v / stack %q", o.Name, o.UsedBy, o.Stack)
		}
	}
	if out.Objects[0].HiddenUsers != 2 {
		t.Errorf("hidden users %d, want 2", out.Objects[0].HiddenUsers)
	}
	var cfg clusterObjectsResponse
	e.getJSON("ops", "/api/v1/clusters/c1/configs", &cfg)
	if len(cfg.Objects) == 0 || cfg.Objects[0].Labels != nil {
		t.Errorf("config labels shown without stacks.view: %+v", cfg.Objects)
	}
}

func TestClusterSecretDetailVersions(t *testing.T) {
	e, _ := newObjEnv(t)
	var d clusterObjectDetail
	if code, body := e.getJSON("root", "/api/v1/clusters/c1/secrets/sec_db_pw_11111111", &d); code != http.StatusOK {
		t.Fatalf("%d: %s", code, body)
	}
	if len(d.Versions) != 2 || d.Versions[0].Name != "sec_db_pw_22222222" || !d.Versions[0].InUse || d.Versions[1].InUse {
		t.Fatalf("versions %+v", d.Versions)
	}
	if code, _ := e.getJSON("root", "/api/v1/clusters/c1/secrets/"+objID('a'), &d); code != http.StatusOK || d.Object.Name != "shared_token" || len(d.Versions) != 1 {
		t.Fatalf("by id: %d %+v", code, d)
	}
	for _, tc := range []struct {
		path string
		want int
	}{
		{"/api/v1/clusters/c1/secrets/nope", http.StatusNotFound},
		{"/api/v1/clusters/c1/secrets/app.conf", http.StatusNotFound},
		{"/api/v1/clusters/c1/secrets/-bad", http.StatusBadRequest},
		{"/api/v1/clusters/c1/configs/shared_token", http.StatusNotFound},
	} {
		if code, body := e.getJSON("root", tc.path, nil); code != tc.want {
			t.Errorf("%s: %d, want %d: %s", tc.path, code, tc.want, body)
		}
	}
}

func TestClusterConfigContent(t *testing.T) {
	e, f := newObjEnv(t)
	var c configContentResponse
	if code, body := e.getJSON("root", "/api/v1/clusters/c1/configs/app.conf/content", &c); code != http.StatusOK {
		t.Fatalf("%d: %s", code, body)
	}
	if c.Encoding != "utf-8" || c.Content != "listen 80\n" || c.Size != 10 || c.ID != objID('d') {
		t.Fatalf("%+v", c)
	}
	if code, _ := e.getJSON("root", "/api/v1/clusters/c1/configs/blob/content", &c); code != http.StatusOK || c.Encoding != "base64" || c.Content != "/wAB" {
		t.Fatalf("binary: %d %+v", code, c)
	}
	if code, _ := e.getJSON("root", "/api/v1/clusters/c1/configs/shared_token/content", nil); code != http.StatusNotFound {
		t.Fatalf("a secret's name read as config: %d", code)
	}
	if len(f.reads) != 2 {
		t.Fatalf("content reads %v", f.reads)
	}
	if n := e.auditCount(audit.ActionClusterConfigRead); n != 2 {
		t.Fatalf("audit entries %d, want one per read", n)
	}
	// The list and the detail never carry content.
	for _, p := range []string{"/api/v1/clusters/c1/configs", "/api/v1/clusters/c1/configs/app.conf"} {
		if _, body := e.getJSON("root", p, nil); strings.Contains(body, "listen 80") {
			t.Errorf("%s carries the content: %s", p, body)
		}
	}
}

func TestClusterObjectsAgentTooOld(t *testing.T) {
	e, f := newObjEnv(t)
	f.err = host.ErrAgentNoSwarmObjects
	rr := e.do(http.MethodGet, "/api/v1/clusters/c1/secrets", e.login("root").AccessToken, nil)
	if rr.Code != http.StatusServiceUnavailable || !strings.Contains(rr.Body.String(), "agent_too_old") {
		t.Fatalf("%d: %s", rr.Code, rr.Body)
	}
}

// Built-in roles on the cluster: every role sees names; only Admin and
// Host Admin read config contents. A role on one of the cluster's nodes
// reaches none of it.
func TestClusterObjectsRoleMatrix(t *testing.T) {
	e, _ := newObjEnv(t)
	for _, tc := range []struct {
		role          string
		list, content int
	}{
		{"viewer", http.StatusOK, http.StatusForbidden},
		{"operator", http.StatusOK, http.StatusForbidden},
		{"deployer", http.StatusOK, http.StatusForbidden},
		{"host-admin", http.StatusOK, http.StatusOK},
		{"admin", http.StatusOK, http.StatusOK},
	} {
		tok := e.clusterUser("c-"+tc.role, tc.role)
		for _, p := range []string{"/api/v1/clusters/c1/secrets", "/api/v1/clusters/c1/secrets/shared_token", "/api/v1/clusters/c1/configs", "/api/v1/clusters/c1/configs/app.conf"} {
			if rr := e.do(http.MethodGet, p, tok, nil); rr.Code != tc.list {
				t.Errorf("%s %s: %d, want %d", tc.role, p, rr.Code, tc.list)
			}
		}
		if rr := e.do(http.MethodGet, "/api/v1/clusters/c1/configs/app.conf/content", tok, nil); rr.Code != tc.content {
			t.Errorf("%s content: %d, want %d", tc.role, rr.Code, tc.content)
		}
	}
	e.role("node-admin", []rbac.Perm{rbac.PermSecretsView, rbac.PermConfigsView, rbac.PermConfigsRead, rbac.PermStacksView}, rbac.Scope{Type: rbac.ScopeHost, Host: "local"})
	e.user("node", "node-admin")
	for _, p := range []string{"/api/v1/clusters/c1/secrets", "/api/v1/clusters/c1/configs", "/api/v1/clusters/c1/configs/app.conf/content"} {
		if code, _ := e.getJSON("node", p, nil); code != http.StatusForbidden {
			t.Errorf("host role on the node %s: %d", p, code)
		}
	}
}

const secretStack = "services:\n  api:\n    image: registry.example/api:1\n    secrets: [db_pw]\nsecrets:\n  db_pw:\n    external: true\n"

// Referencing a secret of the cluster needs secrets.view there: a
// deployer scoped to the stack could otherwise mount any of them.
func TestSwarmDeployExternalSecretNeedsSecretsView(t *testing.T) {
	e := newSwarmDeployEnv(t)
	if _, err := e.mgr.Create("sec", secretStack, ""); err != nil {
		t.Fatal(err)
	}
	stackOnly := rbac.Scope{Type: rbac.ScopeStack, Value: "sec"}
	e.role("stack-deployer", []rbac.Perm{rbac.PermStacksDeploy, rbac.PermStacksView, rbac.PermContainersEnv}, stackOnly)
	e.user("dev", "stack-deployer")
	tok := e.login("dev").AccessToken

	rr := e.do(http.MethodGet, "/api/v1/stacks/sec/swarm-preview?cluster=c1", tok, nil)
	var p swarmPreviewResponse
	_ = json.Unmarshal(rr.Body.Bytes(), &p)
	if rr.Code != http.StatusOK || p.Deployable || p.PlanHash != "" {
		t.Fatalf("preview %d: %s", rr.Code, rr.Body)
	}
	found := false
	for _, f := range p.Refusals {
		found = found || f.Key == "secrets" && strings.Contains(f.Message, "db_pw")
	}
	if !found {
		t.Fatalf("no secrets refusal: %+v", p.Refusals)
	}
	hash := e.planHash(t, "sec")
	if code, _, body := e.deploy("dev", "sec", hash); code != http.StatusForbidden {
		t.Fatalf("deploy without secrets.view: %d %s", code, body)
	}
	if len(e.fake.deploys) != 0 {
		t.Fatalf("written without secrets.view: %d deploys", len(e.fake.deploys))
	}

	e.role("stack-deployer-secrets", []rbac.Perm{rbac.PermSecretsView, rbac.PermConfigsView})
	dev := e.login("dev")
	if _, err := e.h.Roles.AddAssignment(context.Background(), rbac.Assignment{UserID: dev.User.ID, Role: "stack-deployer-secrets", Scope: rbac.Scope{Type: rbac.ScopeCluster, Host: "c1"}}); err != nil {
		t.Fatal(err)
	}
	if code, _, body := e.deploy("dev", "sec", hash); code != http.StatusOK {
		t.Fatalf("deploy with secrets.view on the cluster: %d %s", code, body)
	}
}

const configStack = "services:\n  api:\n    image: registry.example/api:1\n    configs: [app_conf]\nconfigs:\n  app_conf:\n    external: true\n"

// Configs are read the same way: mounting one needs configs.view on the
// cluster, so no deployer reads a config it couldn't see.
func TestSwarmDeployExternalConfigNeedsConfigsView(t *testing.T) {
	e := newSwarmDeployEnv(t)
	if _, err := e.mgr.Create("cfg", configStack, ""); err != nil {
		t.Fatal(err)
	}
	e.role("cfg-deployer", []rbac.Perm{rbac.PermStacksDeploy, rbac.PermStacksView, rbac.PermContainersEnv, rbac.PermSecretsView}, rbac.Scope{Type: rbac.ScopeStack, Value: "cfg"})
	e.user("dev", "cfg-deployer")
	tok := e.login("dev").AccessToken
	rr := e.do(http.MethodGet, "/api/v1/stacks/cfg/swarm-preview?cluster=c1", tok, nil)
	var p swarmPreviewResponse
	_ = json.Unmarshal(rr.Body.Bytes(), &p)
	if p.Deployable || len(p.Refusals) != 1 || p.Refusals[0].Key != "configs" || !strings.Contains(p.Refusals[0].Message, "app_conf") {
		t.Fatalf("preview %d: %s", rr.Code, rr.Body)
	}
	if code, _, body := e.deploy("dev", "cfg", e.planHash(t, "cfg")); code != http.StatusForbidden || len(e.fake.deploys) != 0 {
		t.Fatalf("deploy without configs.view: %d %s, %d deploys", code, body, len(e.fake.deploys))
	}
}
