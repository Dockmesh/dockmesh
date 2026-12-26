package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/stacklock"
)

// serviceSwarm is fakeSwarm whose services report an update state.
type serviceSwarm struct {
	*fakeSwarm
	smu     sync.Mutex
	state   string
	actions []agents.SwarmServiceActionReq
	// modes overrides the mode of a service by name; the others run
	// replicated with one task.
	modes map[string]string
	// images sets the pinned image of a service by name; digests is what
	// the registry has per reference.
	images     map[string]string
	digests    map[string]string
	checks     []agents.SwarmImageCheckReq
	objects    agents.SwarmObjectsResp
	objectsErr error
	// pinned names the services whose stack file gives the digest.
	pinned []string
	// previous are the mounts of the spec a rollback goes back to, nil
	// from an agent that doesn't tell.
	previous *[]agents.SwarmMount
	mounts   []agents.SwarmMount
}

func (f *serviceSwarm) SwarmRotates(string) bool { return false }

func (f *serviceSwarm) SwarmServiceRefs(context.Context, string, agents.SwarmServiceRefsReq) (agents.SwarmWriteResult, error) {
	return agents.SwarmWriteResult{}, errors.New("not used")
}

func (f *serviceSwarm) SwarmService(_ context.Context, _, service string) (agents.SwarmServiceDetail, error) {
	return agents.SwarmServiceDetail{SwarmService: agents.SwarmService{ID: service}, PreviousMounts: f.previous, Mounts: f.mounts}, nil
}

func (f *serviceSwarm) SwarmObjects(context.Context, string) (agents.SwarmObjectsResp, error) {
	return f.objects, f.objectsErr
}

func (f *serviceSwarm) SwarmCheckImages(_ context.Context, _ string, req agents.SwarmImageCheckReq) (agents.SwarmImageCheckResp, error) {
	f.smu.Lock()
	defer f.smu.Unlock()
	f.checks = append(f.checks, req)
	out := agents.SwarmImageCheckResp{}
	for _, i := range req.Images {
		if d, ok := f.digests[i.Image]; ok {
			out.Results = append(out.Results, agents.SwarmImageDigest{Image: i.Image, Digest: d})
		} else {
			out.Results = append(out.Results, agents.SwarmImageDigest{Image: i.Image, Error: "manifest unknown"})
		}
	}
	return out, nil
}

func (f *serviceSwarm) setState(s string) {
	f.smu.Lock()
	defer f.smu.Unlock()
	f.state = s
}

func (f *serviceSwarm) SwarmServices(ctx context.Context, h string) (agents.SwarmServicesResp, error) {
	out, err := f.fakeSwarm.SwarmServices(ctx, h)
	f.smu.Lock()
	defer f.smu.Unlock()
	one := uint64(1)
	for i := range out.Services {
		out.Services[i].UpdateState = f.state
		out.Services[i].Mode = "replicated"
		if out.Services[i].Replicas == nil {
			out.Services[i].Replicas = &one
		}
		if img, ok := f.images[out.Services[i].Name]; ok {
			out.Services[i].Image = img
			out.Services[i].ImagePinned = slices.Contains(f.pinned, out.Services[i].Name)
		}
		if m, ok := f.modes[out.Services[i].Name]; ok {
			out.Services[i].Mode, out.Services[i].Replicas = m, nil
		}
	}
	return out, err
}

func (f *serviceSwarm) SwarmServiceAction(_ context.Context, _ string, req agents.SwarmServiceActionReq) (agents.SwarmWriteResult, error) {
	f.smu.Lock()
	defer f.smu.Unlock()
	f.actions = append(f.actions, req)
	if req.Action == agents.SwarmServiceScale {
		f.mu.Lock()
		if f.replicas == nil {
			f.replicas = map[string]uint64{}
		}
		f.replicas[req.Service] = *req.Replicas
		f.mu.Unlock()
	}
	return agents.SwarmWriteResult{Name: req.Service, ID: req.ID, Action: agents.SwarmActionUpdated}, nil
}

func newServiceEnv(t *testing.T) (*swarmDeployEnv, *serviceSwarm) {
	t.Helper()
	e := newSwarmDeployEnv(t)
	f := &serviceSwarm{fakeSwarm: e.fake, previous: &[]agents.SwarmMount{}}
	e.h.SwarmOps = f
	e.router.Group(func(r chi.Router) {
		r.Use(middleware.NewAuth(e.h.Auth))
		r.Use(e.h.StackScope)
		r.With(middleware.RequirePerm(rbac.PermStacksOperate)).Post("/api/v1/stacks/{name}/swarm-services/{service}/rollback", e.h.SwarmServiceRollback)
		r.With(middleware.RequirePerm(rbac.PermStacksDeploy)).Post("/api/v1/stacks/{name}/swarm-services/{service}/resume", e.h.SwarmServiceResume)
		r.With(middleware.RequirePerm(rbac.PermStacksDeploy)).Post("/api/v1/stacks/{name}/services/{service}/scale", e.h.ScaleService)
		r.With(middleware.RequirePerm(rbac.PermStacksDeploy)).Get("/api/v1/stacks/{name}/swarm-image-updates", e.h.SwarmImageUpdates)
	})
	if _, err := e.mgr.Create("web", webStack, "TOKEN=s3cret\n"); err != nil {
		t.Fatal(err)
	}
	if code, _, body := e.deploy("root", "web", e.planHash(t, "web")); code != http.StatusOK {
		t.Fatalf("deploy %d: %s", code, body)
	}
	return e, f
}

func (e *swarmDeployEnv) serviceAction(user, service, action string) (int, string) {
	rr := e.do(http.MethodPost, "/api/v1/stacks/web/swarm-services/"+service+"/"+action, e.login(user).AccessToken, nil)
	return rr.Code, rr.Body.String()
}

func TestSwarmServiceActions(t *testing.T) {
	e, f := newServiceEnv(t)
	f.setState("paused")
	code, body := e.serviceAction("root", "web", "resume")
	if code != http.StatusOK {
		t.Fatalf("resume %d: %s", code, body)
	}
	var out swarmServiceActionResponse
	if err := json.Unmarshal([]byte(body), &out); err != nil || out.Action != agents.SwarmActionUpdated || out.ClusterID != "c1" {
		t.Fatalf("resume answer %s", body)
	}
	if code, body := e.serviceAction("root", "db", "rollback"); code != http.StatusOK {
		t.Fatalf("rollback %d: %s", code, body)
	}
	if len(f.actions) != 2 || f.actions[0].Service != "web_web" || f.actions[0].Action != agents.SwarmServiceResume ||
		f.actions[1].Service != "web_db" || f.actions[1].Action != agents.SwarmServiceRollback || f.actions[1].ID != "s-web_db" {
		t.Fatalf("actions %+v", f.actions)
	}
	if code, _ := e.serviceAction("root", "nope", "rollback"); code != http.StatusNotFound {
		t.Fatalf("unknown service: %d", code)
	}
	if _, err := e.mgr.Create("onhost", webStack, ""); err != nil {
		t.Fatal(err)
	}
	rr := e.do(http.MethodPost, "/api/v1/stacks/onhost/swarm-services/web/rollback", e.login("root").AccessToken, nil)
	if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "stack_not_on_cluster") {
		t.Fatalf("stack without a cluster: %d: %s", rr.Code, rr.Body)
	}
}

// Operators may roll back but not resume; deployers do both.
func TestSwarmServiceActionAccess(t *testing.T) {
	e, f := newServiceEnv(t)
	f.setState("paused")
	e.role("op-c1", []rbac.Perm{rbac.PermStacksView, rbac.PermStacksOperate}, rbac.Scope{Type: rbac.ScopeCluster, Host: "c1"})
	e.role("dep-c1", []rbac.Perm{rbac.PermStacksView, rbac.PermStacksDeploy}, rbac.Scope{Type: rbac.ScopeCluster, Host: "c1"})
	e.role("op-local", []rbac.Perm{rbac.PermStacksView, rbac.PermStacksOperate, rbac.PermStacksDeploy}, rbac.Scope{Type: rbac.ScopeHost, Host: "local"})
	for _, u := range []string{"op-c1", "dep-c1", "op-local"} {
		e.user("u-"+u, u)
	}
	for _, tc := range []struct {
		user, action string
		want         int
	}{
		{"u-op-c1", "rollback", http.StatusOK},
		{"u-op-c1", "resume", http.StatusForbidden},
		{"u-dep-c1", "resume", http.StatusOK},
		{"u-op-local", "rollback", http.StatusForbidden},
		{"u-op-local", "resume", http.StatusForbidden},
	} {
		if code, body := e.serviceAction(tc.user, "web", tc.action); code != tc.want {
			t.Errorf("%s %s: %d, want %d: %s", tc.user, tc.action, code, tc.want, body)
		}
	}
}

// Rolling back mounts what the previous spec names, so it needs the same
// view rights on the cluster as deploying that spec.
func TestSwarmRollbackNeedsViewOfPreviousObjects(t *testing.T) {
	e, f := newServiceEnv(t)
	f.setState("paused")
	c1 := rbac.Scope{Type: rbac.ScopeCluster, Host: "c1"}
	onStack := rbac.Scope{Type: rbac.ScopeStack, Value: "web"}
	operate := []rbac.Perm{rbac.PermStacksView, rbac.PermStacksOperate}
	with := func(p ...rbac.Perm) []rbac.Perm { return append(slices.Clone(operate), p...) }
	for name, a := range map[string]struct {
		perms []rbac.Perm
		scope rbac.Scope
	}{
		"op":       {operate, c1},
		"op-stack": {with(rbac.PermSecretsView, rbac.PermConfigsView), onStack},
		"op-view":  {with(rbac.PermSecretsView, rbac.PermConfigsView), c1},
	} {
		e.role(name, a.perms, a.scope)
		e.user("u-"+name, name)
	}
	e.role("node-viewer", []rbac.Perm{rbac.PermSecretsView, rbac.PermConfigsView}, rbac.Scope{Type: rbac.ScopeHost, Host: "local"})
	e.user("u-op-node", "op")
	if _, err := e.h.Roles.AddAssignment(context.Background(), rbac.Assignment{UserID: e.login("u-op-node").User.ID, Role: "node-viewer", Scope: rbac.Scope{Type: rbac.ScopeHost, Host: "local"}}); err != nil {
		t.Fatal(err)
	}

	previous := agents.SwarmObjectUse{ServiceID: "s-web_web", Service: "web_web", Previous: true}
	current := agents.SwarmObjectUse{ServiceID: "s-web_web", Service: "web_web", Current: true}
	other := agents.SwarmObjectUse{ServiceID: "s-web_db", Service: "web_db", Previous: true}
	obj := func(use agents.SwarmObjectUse, labels map[string]string) []agents.SwarmObject {
		return []agents.SwarmObject{{ID: objID('a'), Name: "shared", Labels: labels, UsedBy: []agents.SwarmObjectUse{use}}}
	}
	stackLabels := func(stack string) map[string]string {
		return map[string]string{agents.LabelDockmeshObject: agents.ObjectKindStack, agents.LabelStackNamespace: stack, agents.LabelDockmeshKey: "pw"}
	}
	everyone := []string{"op", "op-stack", "op-view", "op-node"}
	for _, tc := range []struct {
		name    string
		objects agents.SwarmObjectsResp
		allowed []string
	}{
		{"previous secret", agents.SwarmObjectsResp{Secrets: obj(previous, nil)}, []string{"op-view"}},
		{"previous config", agents.SwarmObjectsResp{Configs: obj(previous, nil)}, []string{"op-view"}},
		{"both", agents.SwarmObjectsResp{Secrets: obj(previous, nil), Configs: obj(previous, nil)}, []string{"op-view"}},
		{"another stack's secret", agents.SwarmObjectsResp{Secrets: obj(previous, stackLabels("other"))}, []string{"op-view"}},
		{"the stack's own secret", agents.SwarmObjectsResp{Secrets: obj(previous, stackLabels("web"))}, everyone},
		{"only the current spec", agents.SwarmObjectsResp{Secrets: obj(current, nil)}, everyone},
		{"only another service", agents.SwarmObjectsResp{Secrets: obj(other, nil)}, everyone},
		{"cut-off list", agents.SwarmObjectsResp{Truncated: true}, []string{"op-view"}},
	} {
		f.objects = tc.objects
		for _, u := range everyone {
			want := http.StatusForbidden
			if slices.Contains(tc.allowed, u) {
				want = http.StatusOK
			}
			before := len(f.actions)
			code, body := e.serviceAction("u-"+u, "web", "rollback")
			if code != want {
				t.Errorf("%s, %s: %d, want %d: %s", tc.name, u, code, want, body)
			}
			if wrote := len(f.actions) > before; wrote != (want == http.StatusOK) {
				t.Errorf("%s, %s: rollback sent %v", tc.name, u, wrote)
			}
		}
	}

	f.objects, f.objectsErr = agents.SwarmObjectsResp{}, host.ErrAgentNoSwarmObjects
	if code, body := e.serviceAction("u-op", "web", "rollback"); code != http.StatusServiceUnavailable || !strings.Contains(body, "agent_too_old") {
		t.Errorf("unreadable objects: %d: %s", code, body)
	}
	if code, body := e.serviceAction("u-op-view", "web", "rollback"); code != http.StatusOK {
		t.Errorf("unreadable objects with both rights: %d: %s", code, body)
	}
}

// A refused rollback ends the hold of a deploy that is rolling out; the
// cleanup that waits for the rollout still runs once it has finished.
func TestSwarmRefusedRollbackKeepsCleanup(t *testing.T) {
	oldPoll := swarmUpdatePoll
	swarmUpdatePoll = 10 * time.Millisecond
	t.Cleanup(func() { swarmUpdatePoll = oldPoll })
	e, f := newServiceEnv(t)
	f.setState("updating")
	release, err := e.h.StackLocks.TryLock(stacklock.ClusterKey("c1", "web"), stacklock.OpDeploy)
	if err != nil {
		t.Fatal(err)
	}
	settled := make(chan struct{})
	e.h.holdWhileRollingOutThen(context.Background(), "c1", "web", release, func(context.Context) { close(settled) })
	if code, body := e.serviceAction("root", "nope", "rollback"); code != http.StatusNotFound {
		t.Fatalf("rollback of an unknown service: %d: %s", code, body)
	}
	select {
	case <-settled:
		t.Fatal("cleanup ran while the update was rolling out")
	default:
	}
	f.setState("completed")
	select {
	case <-settled:
	case <-time.After(5 * time.Second):
		t.Fatal("cleanup did not run after the rollout")
	}
}

// While Swarm rolls an update out, the stack's cluster lock stays held
// for deploys and resumes; a rollback ends it and a paused update frees it.
func TestSwarmUpdateHoldsTheLock(t *testing.T) {
	oldPoll := swarmUpdatePoll
	swarmUpdatePoll = 10 * time.Millisecond
	t.Cleanup(func() { swarmUpdatePoll = oldPoll })
	e, f := newServiceEnv(t)
	f.setState("updating")
	hash := e.planHash(t, "web")
	if code, _, body := e.deploy("root", "web", hash); code != http.StatusOK {
		t.Fatalf("deploy %d: %s", code, body)
	}
	if code, body := e.serviceAction("root", "web", "resume"); code != http.StatusConflict || !strings.Contains(body, "Swarm rolling update") {
		t.Fatalf("resume while rolling out: %d: %s", code, body)
	}
	if code, _, body := e.deploy("root", "web", hash); code != http.StatusConflict {
		t.Fatalf("deploy while rolling out: %d: %s", code, body)
	}
	// A rollback that writes nothing leaves the rollout held.
	if code, _ := e.serviceAction("root", "nope", "rollback"); code != http.StatusNotFound {
		t.Fatalf("rollback of an unknown service: %d", code)
	}
	if code, _, body := e.deploy("root", "web", hash); code != http.StatusConflict {
		t.Fatalf("deploy after a refused rollback: %d: %s", code, body)
	}
	// A rollback ends the hold: it is what resolves a bad rollout.
	if code, body := e.serviceAction("root", "web", "rollback"); code != http.StatusOK {
		t.Fatalf("rollback while rolling out: %d: %s", code, body)
	}
	f.setState("paused")
	deadline := time.Now().Add(5 * time.Second)
	for {
		code, body := e.serviceAction("root", "web", "rollback")
		if code == http.StatusOK {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("lock not freed after the update paused: %d: %s", code, body)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
