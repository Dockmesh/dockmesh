package handlers

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/moby/moby/api/types/swarm"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/swarmconvert"
)

func newChangesEnv(t *testing.T) (*swarmDeployEnv, *serviceSwarm) {
	t.Helper()
	e, f := newServiceEnv(t)
	e.h.swarmChangesUncached = true
	e.router.Group(func(r chi.Router) {
		r.Use(middleware.NewAuth(e.h.Auth))
		r.Use(e.h.StackScope)
		r.With(middleware.RequirePerm(rbac.PermStacksView)).Get("/api/v1/stacks/{name}/swarm-changes", e.h.SwarmChanges)
		r.With(middleware.RequirePerm(rbac.PermStacksDeploy)).Get("/api/v1/stacks/{name}/swarm-keep-live", e.h.SwarmKeepLivePreview)
		r.With(middleware.RequirePerm(rbac.PermStacksDeploy)).Post("/api/v1/stacks/{name}/swarm-keep-live", e.h.SwarmKeepLive)
	})
	return e, f
}

// changeOutside changes a deployed service the way `docker service
// update` would.
func (f *serviceSwarm) changeOutside(service string, change func(*swarm.ServiceSpec)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.outside == nil {
		f.outside = map[string]func(*swarm.ServiceSpec){}
	}
	f.outside[service] = change
}

// scaleWebOutside scales web_web the way `docker service scale` would.
func (f *serviceSwarm) scaleWebOutside(n uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.replicas == nil {
		f.replicas = map[string]uint64{}
	}
	f.replicas["web_web"] = n
}

func (e *swarmDeployEnv) changes(t *testing.T, user string) (int, swarmChanges, string) {
	t.Helper()
	rr := e.do(http.MethodGet, "/api/v1/stacks/web/swarm-changes", e.login(user).AccessToken, nil)
	var out swarmChanges
	_ = json.Unmarshal(rr.Body.Bytes(), &out)
	return rr.Code, out, rr.Body.String()
}

func changedNames(ch swarmChanges) []string {
	var out []string
	for _, s := range ch.Services {
		out = append(out, s.Name)
	}
	return out
}

func addEnv(kv string) func(*swarm.ServiceSpec) {
	return func(s *swarm.ServiceSpec) {
		c := *s.TaskTemplate.ContainerSpec
		c.Env = append(slices.Clone(c.Env), kv)
		s.TaskTemplate.ContainerSpec = &c
	}
}

func TestSwarmChanges(t *testing.T) {
	e, f := newChangesEnv(t)
	if code, ch, body := e.changes(t, "root"); code != http.StatusOK || len(ch.Services) != 0 || ch.Unknown != "" {
		t.Fatalf("right after the deploy: %d %s", code, body)
	}
	if code, body := e.scale("root", "web", "web", scaleRequest{Replicas: 3}); code != http.StatusOK {
		t.Fatalf("scale %d: %s", code, body)
	}
	if _, ch, body := e.changes(t, "root"); len(ch.Services) != 0 {
		t.Fatalf("a scale through Dockmesh shows as changed outside: %s", body)
	}

	f.scaleWebOutside(5)
	f.changeOutside("web_web", addEnv("DEBUG=on"))
	f.changeOutside("web_db", func(s *swarm.ServiceSpec) {
		c := *s.TaskTemplate.ContainerSpec
		c.Image = "postgres:18@sha256:" + strings.Repeat("e", 64)
		s.TaskTemplate.ContainerSpec = &c
	})
	code, ch, body := e.changes(t, "root")
	if code != http.StatusOK || !slices.Equal(changedNames(ch), []string{"web_db", "web_web"}) || ch.FileChanged {
		t.Fatalf("%d %s", code, body)
	}
	if strings.Contains(body, "s3cret") {
		t.Fatalf("an env value leaked: %s", body)
	}
	db, web := ch.Services[0], ch.Services[1]
	if !db.SpecChanged || db.ReplicasChanged || !reflect.DeepEqual(db.Changes, []swarmconvert.Change{{Field: "image", From: "postgres:17", To: "postgres:18"}}) {
		t.Errorf("db %+v", db)
	}
	want := []swarmconvert.Change{{Field: "replicas", From: "3", To: "5"}, {Field: "env", Added: []string{"DEBUG"}}}
	if !web.SpecChanged || !web.ReplicasChanged || len(web.Changes) != 2 || web.Changes[0].From != want[0].From || web.Changes[0].To != want[0].To ||
		!slices.Equal(web.Changes[1].Added, want[1].Added) {
		t.Errorf("web %+v", web)
	}

	// `docker stack deploy` over a Dockmesh stack drops the spec hash label.
	f.changeOutside("web_db", func(s *swarm.ServiceSpec) { delete(s.Labels, agents.LabelSpecHash) })
	if _, ch, body := e.changes(t, "root"); len(ch.Services) != 2 || !ch.Services[0].Unmarked || ch.Services[0].Changes[0].Field != "unmarked" {
		t.Fatalf("unmarked service: %s", body)
	}

	f.mu.Lock()
	f.exportErr = errClusterGone
	f.mu.Unlock()
	if code, ch, body := e.changes(t, "root"); code != http.StatusOK || ch.Unknown == "" || len(ch.Services) != 0 {
		t.Fatalf("unreadable: %d %s", code, body)
	}
}

var errClusterGone = errors.New("manager gone")

func TestSwarmChangesAccess(t *testing.T) {
	e, f := newChangesEnv(t)
	e.role("view-c1", []rbac.Perm{rbac.PermStacksView}, rbac.Scope{Type: rbac.ScopeCluster, Host: "c1"})
	e.role("view-local", []rbac.Perm{rbac.PermStacksView}, rbac.Scope{Type: rbac.ScopeHost, Host: "local"})
	e.user("u-view-c1", "view-c1")
	e.user("u-view-local", "view-local")
	f.scaleWebOutside(4)
	f.changeOutside("web_db", func(s *swarm.ServiceSpec) {
		c := *s.TaskTemplate.ContainerSpec
		c.Image = "postgres:18"
		s.TaskTemplate.ContainerSpec = &c
	})
	// The file side of a value comes from the stack's environment, which a
	// viewer without env read must not see; replica counts are not.
	code, ch, body := e.changes(t, "u-view-c1")
	if code != http.StatusOK || len(ch.Services) != 2 {
		t.Fatalf("viewer on the cluster: %d %s", code, body)
	}
	for _, s := range ch.Services {
		for _, c := range s.Changes {
			if (c.From != "" || c.To != "") != (c.Field == "replicas") {
				t.Errorf("viewer got %+v", c)
			}
		}
	}
	if _, ch, _ := e.changes(t, "root"); ch.Services[0].Changes[0].To != "postgres:18" {
		t.Errorf("env reader lost the values: %+v", ch.Services[0].Changes)
	}
	if code, _, body := e.changes(t, "u-view-local"); code != http.StatusForbidden {
		t.Errorf("viewer on a manager host: %d %s", code, body)
	}
}

// A deploy shows what it overwrites and needs that confirmed; a service
// scaled outside goes back to the count Dockmesh set.
func TestSwarmDeployAsksBeforeOverwritingOutsideChanges(t *testing.T) {
	e, f := newChangesEnv(t)
	if code, body := e.scale("root", "web", "web", scaleRequest{Replicas: 3}); code != http.StatusOK {
		t.Fatalf("scale %d: %s", code, body)
	}
	f.scaleWebOutside(5)
	f.changeOutside("web_web", addEnv("DEBUG=on"))
	p := e.preview(t, "web")
	if len(p.ChangedOutside) != 1 || p.ChangedOutside[0].Name != "web_web" {
		t.Fatalf("preview %+v", p.ChangedOutside)
	}
	if code, _, body := e.deploy("root", "web", p.PlanHash); code != http.StatusConflict || !strings.Contains(body, "swarm_changed_outside") {
		t.Fatalf("unconfirmed: %d %s", code, body)
	}
	f.changeOutside("web_web", addEnv("DEBUG=off"))
	if code, _, body := e.deployWith("root", "web", swarmDeployRequest{PlanHash: p.PlanHash, OverwriteOutside: true}); code != http.StatusConflict || !strings.Contains(body, "swarm_plan_changed") {
		t.Fatalf("changed after the preview: %d %s", code, body)
	}
	p = e.preview(t, "web")
	n := len(e.fake.deploys)
	if code, _, body := e.deployWith("root", "web", swarmDeployRequest{PlanHash: p.PlanHash, OverwriteOutside: true}); code != http.StatusOK {
		t.Fatalf("confirmed: %d %s", code, body)
	}
	if len(e.fake.deploys) != n+1 {
		t.Fatalf("%d deploys", len(e.fake.deploys))
	}
	for _, s := range e.fake.deploys[n].Services {
		r := s.Spec.Mode.Replicated
		switch s.Spec.Name {
		case "web_web":
			if r == nil || r.Replicas == nil || *r.Replicas != 3 {
				t.Errorf("web_web not back at 3 replicas: %+v", r)
			}
		case "web_db":
			if r == nil || r.Replicas != nil {
				t.Errorf("web_db got a count: %+v", r)
			}
		}
	}
	f.changeOutside("web_web", nil)
	f.scaleWebOutside(3)
	if _, ch, body := e.changes(t, "root"); len(ch.Services) != 0 {
		t.Fatalf("after the redeploy: %s", body)
	}
}

func TestSwarmKeepLive(t *testing.T) {
	e, f := newChangesEnv(t)
	f.scaleWebOutside(5)
	if code, body := e.scale("root", "web", "db", scaleRequest{Replicas: 1}); code != http.StatusOK {
		t.Fatalf("scale %d: %s", code, body)
	}
	if code, body := e.scale("root", "web", "web", scaleRequest{Replicas: 2}); code != http.StatusOK {
		t.Fatalf("scale %d: %s", code, body)
	}
	f.scaleWebOutside(4)
	f.changeOutside("web_web", addEnv("DEBUG=on"))
	rr := e.do(http.MethodGet, "/api/v1/stacks/web/swarm-keep-live", e.login("root").AccessToken, nil)
	var p keepLivePreview
	if err := json.Unmarshal(rr.Body.Bytes(), &p); rr.Code != http.StatusOK || err != nil {
		t.Fatalf("preview %d: %s", rr.Code, rr.Body)
	}
	if !slices.Equal(p.Services, []string{"web"}) || len(p.NotCarried) != 0 || !strings.Contains(p.Compose, "DEBUG=${WEB_DEBUG}") ||
		!strings.Contains(p.Compose, "replicas: 4") || strings.Contains(rr.Body.String(), "s3cret") || !strings.Contains(p.Compose, "postgres:17") {
		t.Fatalf("preview %s", rr.Body)
	}
	e.role("view-env", []rbac.Perm{rbac.PermStacksView, rbac.PermContainersEnv}, rbac.Scope{Type: rbac.ScopeCluster, Host: "c1"})
	e.role("deploy-local", []rbac.Perm{rbac.PermStacksView, rbac.PermStacksDeploy, rbac.PermContainersEnv}, rbac.Scope{Type: rbac.ScopeHost, Host: "local"})
	for _, u := range []string{"view-env", "deploy-local"} {
		e.user("u-"+u, u)
		if rr := e.do(http.MethodPost, "/api/v1/stacks/web/swarm-keep-live", e.login("u-"+u).AccessToken, keepLiveRequest{PlanHash: p.PlanHash}); rr.Code != http.StatusForbidden {
			t.Fatalf("%s: %d %s", u, rr.Code, rr.Body)
		}
	}
	if rr := e.do(http.MethodPost, "/api/v1/stacks/web/swarm-keep-live", e.login("root").AccessToken, keepLiveRequest{PlanHash: "stale"}); rr.Code != http.StatusConflict {
		t.Fatalf("stale hash: %d %s", rr.Code, rr.Body)
	}
	n := len(e.fake.deploys)
	if rr := e.do(http.MethodPost, "/api/v1/stacks/web/swarm-keep-live", e.login("root").AccessToken, keepLiveRequest{PlanHash: p.PlanHash}); rr.Code != http.StatusOK {
		t.Fatalf("keep %d: %s", rr.Code, rr.Body)
	}
	if len(e.fake.deploys) != n {
		t.Fatal("keeping the running state wrote to the cluster")
	}
	if _, ch, body := e.changes(t, "root"); len(ch.Services) != 0 {
		t.Fatalf("still changed after keep: %s", body)
	}
	d, err := e.mgr.Get("web")
	if err != nil || d.Compose != p.Compose || !strings.Contains(d.Env, "WEB_DEBUG=on") || !strings.Contains(d.Env, "TOKEN=s3cret") {
		t.Fatalf("files %v\n%s\n%s", err, d.Compose, d.Env)
	}
	pr := e.preview(t, "web")
	if len(pr.ChangedOutside) != 0 || pr.ChangedOutsideUnknown != "" {
		t.Fatalf("deploy preview after keep: %+v", pr.ChangedOutside)
	}
	if rr := e.do(http.MethodGet, "/api/v1/stacks/web/swarm-keep-live", e.login("root").AccessToken, nil); rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "swarm_not_changed_outside") {
		t.Fatalf("nothing left to keep: %d %s", rr.Code, rr.Body)
	}
}

// Kept as external ones, a new value of the stack's own secret or config
// would no longer reach the service.
func TestSwarmKeepLiveKeepsOwnObjects(t *testing.T) {
	e, f := newChangesEnv(t)
	newObjectStack(t, e)
	if code, body := e.confirmedDeploy(t); code != http.StatusOK {
		t.Fatalf("deploy %d: %s", code, body)
	}
	for _, svc := range []string{"api", "web"} {
		f.changeOutside("sec_"+svc, addEnv("DEBUG=on"))
	}
	rr := e.do(http.MethodGet, "/api/v1/stacks/sec/swarm-keep-live", e.login("root").AccessToken, nil)
	var p keepLivePreview
	if err := json.Unmarshal(rr.Body.Bytes(), &p); rr.Code != http.StatusOK || err != nil {
		t.Fatalf("preview %d: %s", rr.Code, rr.Body)
	}
	if len(p.Services) != 2 || len(p.NotCarried) != 0 || strings.Contains(p.Compose, "external: true") || !strings.Contains(p.Compose, "source: db_pw") {
		t.Fatalf("services %v, not carried %+v\n%s", p.Services, p.NotCarried, p.Compose)
	}

	if _, err := e.mgr.Update("sec", objectStack, "DB_PW=hunter3-secret\nGREETING=world\n"); err != nil {
		t.Fatal(err)
	}
	rr = e.do(http.MethodGet, "/api/v1/stacks/sec/swarm-keep-live", e.login("root").AccessToken, nil)
	if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "secret db_pw") {
		t.Fatalf("with a new value not deployed yet: %d %s", rr.Code, rr.Body)
	}
}

func TestSwarmKeepLiveNeedsViewOfForeignSecrets(t *testing.T) {
	e, f := newChangesEnv(t)
	f.changeOutside("web_web", func(s *swarm.ServiceSpec) {
		s.TaskTemplate.ContainerSpec.Secrets = append(s.TaskTemplate.ContainerSpec.Secrets, &swarm.SecretReference{
			SecretID: "x1", SecretName: "payroll_key", File: &swarm.SecretReferenceFileTarget{Name: "payroll_key", UID: "0", GID: "0", Mode: 0o444},
		})
	})
	perms := []rbac.Perm{rbac.PermStacksView, rbac.PermStacksDeploy, rbac.PermStacksUpdate, rbac.PermContainersEnv}
	e.role("keeper", perms, rbac.Scope{Type: rbac.ScopeStack, Host: "c1", Value: "web"})
	e.user("keeper", "keeper")
	tok := e.login("keeper").AccessToken
	const path = "/api/v1/stacks/web/swarm-keep-live"
	for _, rr := range []*httptest.ResponseRecorder{
		e.do(http.MethodGet, path, tok, nil),
		e.do(http.MethodPost, path, tok, keepLiveRequest{PlanHash: "x"}),
	} {
		if rr.Code != http.StatusForbidden || strings.Contains(rr.Body.String(), "payroll_key") {
			t.Errorf("without secrets.view: %d %s", rr.Code, rr.Body)
		}
	}
	if rr := e.do(http.MethodGet, path, e.login("root").AccessToken, nil); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "payroll_key") {
		t.Errorf("admin: %d %s", rr.Code, rr.Body)
	}
	f.changeOutside("web_web", addEnv("DEBUG=on"))
	if rr := e.do(http.MethodGet, path, tok, nil); rr.Code != http.StatusOK {
		t.Errorf("only an env change: %d %s", rr.Code, rr.Body)
	}
}

// Reads of the changes are reused for a while; a write by Dockmesh drops
// them, an outside change shows once they expire.
func TestSwarmChangesCache(t *testing.T) {
	e, f := newChangesEnv(t)
	e.h.swarmChangesUncached = false
	count := func() int {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.exports
	}
	e.changes(t, "root")
	n := count()
	f.scaleWebOutside(4)
	if _, ch, _ := e.changes(t, "root"); count() != n || len(ch.Services) != 0 {
		t.Fatalf("second read exported again (%d → %d) or was fresh: %+v", n, count(), ch.Services)
	}
	if code, body := e.scale("root", "web", "db", scaleRequest{Replicas: 2}); code != http.StatusOK {
		t.Fatalf("scale %d: %s", code, body)
	}
	if _, ch, body := e.changes(t, "root"); count() == n || len(ch.Services) != 1 {
		t.Fatalf("read after a Dockmesh write was not fresh: %s", body)
	}
}

// An agent too old to read the stack's services is named as the cause; the
// deploy doesn't ask to confirm changes nobody could have seen.
func TestSwarmDeployOldAgentBeforeOutsideChanges(t *testing.T) {
	e, _ := newChangesEnv(t)
	hash := e.planHash(t, "web")
	e.fake.exportErr = host.ErrAgentNoSwarmAdopt
	const want = "Manager agent too old for this stack. Update the agent on local."

	if p := e.preview(t, "web"); p.Deployable || p.PlanHash != "" || p.ChangedOutsideUnknown != "" ||
		len(p.Refusals) != 1 || p.Refusals[0].Message != want {
		t.Errorf("preview %+v", p)
	}
	n := len(e.fake.deploys)
	for _, overwrite := range []bool{false, true} {
		code, _, body := e.deployWith("root", "web", swarmDeployRequest{PlanHash: hash, OverwriteOutside: overwrite})
		if code != http.StatusConflict || !strings.Contains(body, "swarm_agent_too_old") || !strings.Contains(body, want) {
			t.Errorf("deploy, overwrite %v: %d %s", overwrite, code, body)
		}
	}
	if len(e.fake.deploys) != n {
		t.Error("a refused deploy wrote")
	}
	if _, ch, body := e.changes(t, "root"); !strings.Contains(ch.Unknown, "too old") || strings.Contains(ch.Unknown, "local") {
		t.Errorf("changes: %s", body)
	}
}

func TestSwarmStackServices(t *testing.T) {
	e, f := newChangesEnv(t)
	e.router.Group(func(r chi.Router) {
		r.Use(middleware.NewAuth(e.h.Auth))
		r.Use(e.h.StackScope)
		r.With(middleware.RequirePerm(rbac.PermStacksView)).Get("/api/v1/stacks/{name}/swarm-services", e.h.SwarmStackServices)
	})
	e.role("view-web", []rbac.Perm{rbac.PermStacksView}, rbac.Scope{Type: rbac.ScopeStack, Host: "c1", Value: "web"})
	e.role("view-other", []rbac.Perm{rbac.PermStacksView}, rbac.Scope{Type: rbac.ScopeStack, Host: "c1", Value: "other"})
	e.role("view-c1", []rbac.Perm{rbac.PermStacksView}, rbac.Scope{Type: rbac.ScopeCluster, Host: "c1"})
	e.role("view-local", []rbac.Perm{rbac.PermStacksView}, rbac.Scope{Type: rbac.ScopeHost, Host: "local"})
	e.role("images-c1", []rbac.Perm{rbac.PermImagesView}, rbac.Scope{Type: rbac.ScopeCluster, Host: "c1"})
	f.extra = append(f.extra, agents.SwarmService{ID: "x", Name: "other_app", Stack: "other"})
	for user, want := range map[string]int{
		"root": http.StatusOK, "view-web": http.StatusOK, "view-c1": http.StatusOK,
		"view-other": http.StatusForbidden, "view-local": http.StatusForbidden, "images-c1": http.StatusForbidden,
	} {
		if user != "root" {
			e.user("u-"+user, user)
			user = "u-" + user
		}
		rr := e.do(http.MethodGet, "/api/v1/stacks/web/swarm-services", e.login(user).AccessToken, nil)
		if rr.Code != want {
			t.Errorf("%s: %d, want %d: %s", user, rr.Code, want, rr.Body)
		}
		if want != http.StatusOK {
			continue
		}
		var out stackSwarmServicesResponse
		if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		if out.ClusterID != "c1" || len(out.Services) != 2 {
			t.Errorf("%s: %s", user, rr.Body)
		}
	}
	if _, err := e.mgr.Create("host-only", "services:\n  a:\n    image: nginx\n", ""); err != nil {
		t.Fatal(err)
	}
	if rr := e.do(http.MethodGet, "/api/v1/stacks/host-only/swarm-services", e.login("root").AccessToken, nil); rr.Code != http.StatusConflict {
		t.Errorf("stack without a cluster: %d %s", rr.Code, rr.Body)
	}
}
