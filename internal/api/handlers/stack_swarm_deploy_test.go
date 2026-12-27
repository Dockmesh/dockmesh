package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/api/types/swarm"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/clusters"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/migration"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/stacklock"
	"github.com/dockmesh/dockmesh/internal/stacks"
	"github.com/dockmesh/dockmesh/internal/swarmconvert"
)

// fakeSwarm records writes. With applied set, the service list shows the
// specs of the last deploy as running, whatever the deploy answered.
type fakeSwarm struct {
	mu      sync.Mutex
	deploys []agents.SwarmDeployReq
	hosts   []string
	err     error
	resp    *agents.SwarmDeployResp
	applied bool
	// extra and extraNets run on the cluster besides the last deploy.
	extra     []agents.SwarmService
	extraNets []agents.SwarmNetwork
	truncated bool
	removes   []agents.SwarmRemoveReq
	removeErr error
	// stuck are objects a remove can't remove.
	stuck map[string]bool
	// old lists managers whose agent predates the container options.
	old map[string]bool
	// outside changes a deployed service as `docker service update` would;
	// exportErr fails the export.
	outside   map[string]func(*swarm.ServiceSpec)
	exportErr error
	exports   int
	// replicas is the running count of services whose deploy set none.
	replicas map[string]uint64
	// objects are the cluster's secrets and configs; deploys add theirs.
	objects agents.SwarmObjectsResp
	// oldObjects lists managers whose agent predates stack objects.
	oldObjects map[string]bool
	collects   []agents.SwarmObjectsGCReq
}

// live is the last deploy's services as the daemon keeps them: images
// pinned, networks by id, replicas filled in, outside changes applied.
// The caller holds mu.
func (f *fakeSwarm) live() ([]swarm.Service, []network.Summary) {
	if !f.applied || len(f.deploys) == 0 {
		return nil, nil
	}
	last := f.deploys[len(f.deploys)-1]
	var svcs []swarm.Service
	for _, w := range last.Services {
		spec := w.Spec
		cs := *spec.TaskTemplate.ContainerSpec
		cs.Image += "@sha256:" + strings.Repeat("d", 64)
		spec.TaskTemplate.ContainerSpec = &cs
		spec.TaskTemplate.Networks = append([]swarm.NetworkAttachmentConfig(nil), spec.TaskTemplate.Networks...)
		for i := range spec.TaskTemplate.Networks {
			spec.TaskTemplate.Networks[i].Target = "n-" + spec.TaskTemplate.Networks[i].Target
		}
		if r := spec.Mode.Replicated; r != nil && r.Replicas == nil {
			n, ok := f.replicas[spec.Name]
			if !ok {
				n = 1
			}
			spec.Mode.Replicated = &swarm.ReplicatedService{Replicas: &n}
		}
		spec.Labels = maps.Clone(spec.Labels)
		if fn := f.outside[spec.Name]; fn != nil {
			fn(&spec)
		}
		svcs = append(svcs, swarm.Service{ID: "s-" + spec.Name, Spec: spec})
	}
	var nets []network.Summary
	for _, n := range last.Networks {
		nets = append(nets, network.Summary{Network: network.Network{ID: "n-" + n.Name, Name: n.Name, Scope: "swarm", Labels: n.Labels}})
	}
	for _, n := range last.ExternalNetworks {
		nets = append(nets, network.Summary{Network: network.Network{ID: "n-" + n, Name: n, Scope: "swarm"}})
	}
	return svcs, nets
}

func (f *fakeSwarm) SwarmAdopt(context.Context, string, agents.SwarmAdoptReq) (agents.SwarmAdoptResp, error) {
	return agents.SwarmAdoptResp{}, agents.ErrSwarmWriteRefused
}

func (f *fakeSwarm) SwarmExport(_ context.Context, _ string, req agents.SwarmExportReq) (agents.SwarmExportResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.exports++
	if f.exportErr != nil {
		return agents.SwarmExportResp{}, f.exportErr
	}
	svcs, nets := f.live()
	out := agents.SwarmExportResp{Networks: nets}
	for _, s := range svcs {
		if s.Spec.Labels[agents.LabelStackNamespace] == req.Stack {
			out.Services = append(out.Services, s)
		}
	}
	if len(out.Services) == 0 {
		return out, agents.ErrSwarmWriteRefused
	}
	return out, nil
}

func (f *fakeSwarm) SwarmTakesContainerOptions(hostID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return !f.old[hostID]
}

func (f *fakeSwarm) SwarmTakesStackObjects(hostID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return !f.oldObjects[hostID]
}

func (f *fakeSwarm) SwarmCollectObjects(_ context.Context, _ string, req agents.SwarmObjectsGCReq) (agents.SwarmObjectsGCResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.collects = append(f.collects, req)
	return agents.SwarmObjectsGCResp{}, nil
}

func (f *fakeSwarm) SwarmObjects(context.Context, string) (agents.SwarmObjectsResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return agents.SwarmObjectsResp{
		Secrets: append([]agents.SwarmObject{}, f.objects.Secrets...),
		Configs: append([]agents.SwarmObject{}, f.objects.Configs...), Truncated: f.objects.Truncated,
	}, nil
}

func (f *fakeSwarm) SwarmConfigContent(context.Context, string, string) (agents.SwarmConfigContentResp, error) {
	return agents.SwarmConfigContentResp{}, agents.ErrSwarmObjectNotFound
}

func (f *fakeSwarm) SwarmRemove(_ context.Context, _ string, req agents.SwarmRemoveReq) (agents.SwarmRemoveResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removes = append(f.removes, req)
	if f.removeErr != nil {
		return agents.SwarmRemoveResp{}, f.removeErr
	}
	result := func(name string) agents.SwarmWriteResult {
		if f.stuck[name] {
			return agents.SwarmWriteResult{Name: name, Action: agents.SwarmActionFailed, Error: "in use"}
		}
		return agents.SwarmWriteResult{Name: name, Action: agents.SwarmActionRemoved}
	}
	out := agents.SwarmRemoveResp{}
	for _, s := range req.Services {
		out.Services = append(out.Services, result(s))
	}
	for _, n := range req.Networks {
		out.Networks = append(out.Networks, result(n))
	}
	for _, n := range req.Secrets {
		out.Secrets = append(out.Secrets, result(n))
	}
	for _, n := range req.Configs {
		out.Configs = append(out.Configs, result(n))
	}
	return out, nil
}

func (f *fakeSwarm) SwarmNetworks(context.Context, string) (agents.SwarmNetworksResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := agents.SwarmNetworksResp{Networks: append([]agents.SwarmNetwork{}, f.extraNets...), Truncated: f.truncated}
	if f.applied && len(f.deploys) > 0 {
		last := f.deploys[len(f.deploys)-1]
		for _, n := range last.Networks {
			out.Networks = append(out.Networks, agents.SwarmNetwork{ID: "n-" + n.Name, Name: n.Name, Stack: last.Stack, Dockmesh: true})
		}
	}
	return out, nil
}

func (f *fakeSwarm) SwarmDeploy(_ context.Context, hostID string, req agents.SwarmDeployReq) (agents.SwarmDeployResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deploys = append(f.deploys, req)
	f.hosts = append(f.hosts, hostID)
	if f.err != nil {
		return agents.SwarmDeployResp{}, f.err
	}
	if f.resp != nil {
		return *f.resp, nil
	}
	out := agents.SwarmDeployResp{}
	for _, n := range req.Networks {
		out.Networks = append(out.Networks, agents.SwarmWriteResult{Name: n.Name, ID: "n-" + n.Name, Action: agents.SwarmActionCreated})
	}
	for _, o := range req.Objects {
		list := &f.objects.Secrets
		res := &out.Secrets
		if o.Kind == agents.SwarmObjectConfig {
			list, res = &f.objects.Configs, &out.Configs
		}
		action := agents.SwarmActionExists
		if !slices.ContainsFunc(*list, func(x agents.SwarmObject) bool { return x.Name == o.Name }) {
			*list = append(*list, agents.SwarmObject{ID: "o-" + o.Name, Name: o.Name, Labels: o.Labels})
			action = agents.SwarmActionCreated
		}
		*res = append(*res, agents.SwarmWriteResult{Name: o.Name, ID: "o-" + o.Name, Action: action})
	}
	for _, s := range req.Services {
		out.Services = append(out.Services, agents.SwarmWriteResult{Name: s.Spec.Name, ID: "s-" + s.Spec.Name, Action: agents.SwarmActionCreated})
	}
	return out, nil
}

func (f *fakeSwarm) SwarmServices(context.Context, string) (agents.SwarmServicesResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := agents.SwarmServicesResp{Services: append([]agents.SwarmService{}, f.extra...)}
	if !f.applied || len(f.deploys) == 0 {
		return out, nil
	}
	svcs, _ := f.live()
	for _, s := range svcs {
		var n *uint64
		if r := s.Spec.Mode.Replicated; r != nil {
			n = r.Replicas
		}
		out.Services = append(out.Services, agents.SwarmService{
			ID: s.ID, Name: s.Spec.Name, Stack: s.Spec.Labels[agents.LabelStackNamespace], Replicas: n,
			SpecHash: s.Spec.Labels[agents.LabelSpecHash], RunningTasks: 1, DesiredTasks: 1,
		})
	}
	return out, nil
}

func (f *fakeSwarm) RegistryAuthFor(_ context.Context, _ string, images []string) (map[string]string, error) {
	out := map[string]string{}
	for _, img := range images {
		if strings.HasPrefix(img, "registry.example/") {
			out[img] = "blob"
		}
	}
	return out, nil
}

type swarmDeployEnv struct {
	*authzEnv
	mgr  *stacks.Manager
	fake *fakeSwarm
}

func newSwarmDeployEnv(t *testing.T) *swarmDeployEnv {
	t.Helper()
	e := newScopeEnv(t)
	e.h.Clusters = clusters.New(e.db, swarmHosts{})
	mgr, err := stacks.NewManager(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { mgr.Close() })
	mgr.SetSumStore(stacks.NewSumStore(e.db))
	e.h.Stacks = mgr
	e.h.Deployments = stacks.NewDeploymentStore(e.db)
	e.h.StackLocks = stacklock.New()
	e.h.Migrations = migration.NewService(e.db, host.NewFixedRegistry(), mgr, e.h.Deployments)
	fake := &fakeSwarm{applied: true}
	e.h.SwarmOps = fake
	e.h.swarmNoGrace = true
	e.router.Group(func(r chi.Router) {
		r.Use(middleware.NewAuth(e.h.Auth))
		r.Use(e.h.StackScope)
		r.With(middleware.RequirePerm(rbac.PermStacksDeploy)).Get("/api/v1/stacks/{name}/swarm-preview", e.h.SwarmPreview)
		r.With(middleware.RequirePerm(rbac.PermStacksDeploy)).Post("/api/v1/stacks/{name}/swarm-deploy", e.h.SwarmDeploy)
	})
	root := e.user("root", "admin")
	ctx := middleware.WithIdentity(context.Background(), middleware.Identity{UserID: root.ID, Access: e.h.Roles.AccessFor(root.ID)})
	if rr := clusterCall(ctx, e.h.CreateCluster, http.MethodPost, createClusterRequest{HostID: "local", Name: "prod"}); rr.Code != http.StatusCreated {
		t.Fatalf("create cluster %d: %s", rr.Code, rr.Body)
	}
	return &swarmDeployEnv{authzEnv: e, mgr: mgr, fake: fake}
}

func (e *swarmDeployEnv) planHash(t *testing.T, stack string) string {
	t.Helper()
	p := e.preview(t, stack)
	if p.PlanHash == "" {
		t.Fatalf("preview of %s without a plan hash: %+v", stack, p)
	}
	return p.PlanHash
}

func (e *swarmDeployEnv) deploy(user, stack, hash string) (int, swarmDeployResponse, string) {
	return e.deployWith(user, stack, swarmDeployRequest{PlanHash: hash})
}

func (e *swarmDeployEnv) deployWith(user, stack string, body swarmDeployRequest) (int, swarmDeployResponse, string) {
	rr := e.do(http.MethodPost, "/api/v1/stacks/"+stack+"/swarm-deploy?cluster=c1", e.login(user).AccessToken, body)
	var out swarmDeployResponse
	_ = json.Unmarshal(rr.Body.Bytes(), &out)
	return rr.Code, out, rr.Body.String()
}

const webStack = "services:\n  web:\n    image: registry.example/web:1\n    environment:\n      TOKEN: ${TOKEN}\n  db:\n    image: postgres:17\n"

func TestSwarmDeployWrites(t *testing.T) {
	e := newSwarmDeployEnv(t)
	if _, err := e.mgr.Create("web", webStack, "TOKEN=s3cret\n"); err != nil {
		t.Fatal(err)
	}
	code, out, body := e.deploy("root", "web", e.planHash(t, "web"))
	if code != http.StatusOK || out.Outcome != swarmOutcomeApplied || out.Manager != "local" {
		t.Fatalf("%d: %s", code, body)
	}
	if len(e.fake.deploys) != 1 {
		t.Fatalf("%d deploys", len(e.fake.deploys))
	}
	req := e.fake.deploys[0]
	if len(req.Networks) != 1 || req.Networks[0].Labels[agents.LabelDockmeshStack] != "web" {
		t.Fatalf("networks %+v", req.Networks)
	}
	auth := map[string]string{}
	for _, s := range req.Services {
		if s.Spec.Labels[agents.LabelSpecHash] == "" {
			t.Fatalf("service %s without a spec hash", s.Spec.Name)
		}
		auth[s.Spec.Name] = s.RegistryAuth
	}
	if auth["web_web"] != "blob" || auth["web_db"] != "" {
		t.Fatalf("registry auth %v", auth)
	}
	for _, s := range out.Services {
		if s.RunningTasks != 1 || s.Applied != nil {
			t.Fatalf("service outcome %+v", s)
		}
	}
	d, err := e.h.Deployments.Get(context.Background(), "web")
	if err != nil || d == nil || d.TargetKind != stacks.TargetCluster || d.TargetID != "c1" || d.HostID != "" {
		t.Fatalf("deployment %+v, %v", d, err)
	}

	// The same files deploy again to the same cluster; a changed file
	// needs a new preview.
	if code, _, body := e.deploy("root", "web", e.planHash(t, "web")); code != http.StatusOK {
		t.Fatalf("redeploy %d: %s", code, body)
	}
	old := e.planHash(t, "web")
	if _, err := e.mgr.Update("web", strings.Replace(webStack, "postgres:17", "postgres:18", 1), "TOKEN=s3cret\n"); err != nil {
		t.Fatal(err)
	}
	if code, _, body := e.deploy("root", "web", old); code != http.StatusConflict || !strings.Contains(body, "swarm_plan_changed") {
		t.Fatalf("stale plan %d: %s", code, body)
	}
}

func TestSwarmDeployRefusals(t *testing.T) {
	e := newSwarmDeployEnv(t)
	for name, src := range map[string]string{
		"onhost": "services:\n  web:\n    image: nginx\n",
		"bad":    "services:\n  web:\n    image: nginx\n    privileged: true\n",
		"named":  "services:\n  web:\n    image: nginx\n    networks: [n]\nnetworks:\n  n:\n    name: other_default\n",
		"label":  "services:\n  web:\n    image: nginx\n    deploy:\n      mode: global\n    labels:\n      com.docker.compose.project: victim\n",
	} {
		if _, err := e.mgr.Create(name, src, ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.h.Deployments.Set(context.Background(), "onhost", "local", "deployed"); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		stack, hash string
		want        int
		code        string
	}{
		{"onhost", "x", http.StatusConflict, "stack_other_target"},
		{"bad", "x", http.StatusUnprocessableEntity, "swarm_refused"},
		{"named", "x", http.StatusUnprocessableEntity, "swarm_refused"},
		{"label", "x", http.StatusUnprocessableEntity, "reserved for Dockmesh"},
		{"missing", "x", http.StatusNotFound, ""},
	}
	for _, tt := range tests {
		t.Run(tt.stack, func(t *testing.T) {
			code, _, body := e.deploy("root", tt.stack, tt.hash)
			if code != tt.want || !strings.Contains(body, tt.code) {
				t.Fatalf("%d: %s", code, body)
			}
		})
	}
	if code, _, _ := e.deploy("root", "bad", ""); code != http.StatusBadRequest {
		t.Fatalf("no plan hash: %d", code)
	}
	if len(e.fake.deploys) != 0 {
		t.Fatalf("a refused deploy wrote: %+v", e.fake.deploys)
	}
}

// The proxy reaches a service only when its task containers carry the
// opt-in label, so a stack must be able to set it; as a service label it
// would do nothing.
func TestSwarmDeployTunnelLabel(t *testing.T) {
	e := newSwarmDeployEnv(t)
	const svc = "services:\n  web:\n    image: nginx\n"
	const opt = "labels:\n        dockmesh.tunnel: \"true\"\n        dockmesh.tunnel.ports: \"8080\"\n"
	for name, src := range map[string]string{
		"routed": svc + "    " + opt,
		"svclab": svc + "    deploy:\n      " + opt,
		"netlab": svc + "    networks: [n]\nnetworks:\n  n:\n    " + opt,
	} {
		if _, err := e.mgr.Create(name, src, ""); err != nil {
			t.Fatal(err)
		}
	}
	code, _, body := e.deploy("root", "routed", e.planHash(t, "routed"))
	if code != http.StatusOK || len(e.fake.deploys) != 1 {
		t.Fatalf("%d: %s", code, body)
	}
	spec := e.fake.deploys[0].Services[0].Spec
	if l := spec.TaskTemplate.ContainerSpec.Labels; l["dockmesh.tunnel"] != "true" || l["dockmesh.tunnel.ports"] != "8080" {
		t.Fatalf("container labels %v", l)
	}
	for stack, key := range map[string]string{"svclab": "deploy.labels dockmesh.tunnel", "netlab": "networks n labels dockmesh.tunnel"} {
		if p := e.preview(t, stack); p.Deployable || !slices.ContainsFunc(p.Refusals, func(f swarmconvert.Finding) bool { return f.Key == key }) {
			t.Fatalf("%s: refusals %+v", stack, p.Refusals)
		}
	}
}

// Deploy rights on the cluster are what counts; a host role on the manager
// or a cluster role without deploy is refused. A stack not deployed
// anywhere yet has no target, which a cluster role doesn't reach.
func TestSwarmDeployAccess(t *testing.T) {
	e := newSwarmDeployEnv(t)
	for _, name := range []string{"web", "fresh"} {
		if _, err := e.mgr.Create(name, webStack, "TOKEN=s3cret\n"); err != nil {
			t.Fatal(err)
		}
	}
	hash := e.planHash(t, "web")
	if code, _, body := e.deploy("root", "web", hash); code != http.StatusOK {
		t.Fatalf("first deploy %d: %s", code, body)
	}
	e.role("deploy-c1", []rbac.Perm{rbac.PermStacksView, rbac.PermStacksDeploy}, rbac.Scope{Type: rbac.ScopeCluster, Host: "c1"})
	e.role("view-c1", []rbac.Perm{rbac.PermStacksView}, rbac.Scope{Type: rbac.ScopeCluster, Host: "c1"})
	e.role("deploy-local", []rbac.Perm{rbac.PermStacksView, rbac.PermStacksDeploy}, rbac.Scope{Type: rbac.ScopeHost, Host: "local"})
	e.role("deploy-c2", []rbac.Perm{rbac.PermStacksView, rbac.PermStacksDeploy}, rbac.Scope{Type: rbac.ScopeCluster, Host: "c2"})
	for _, u := range []string{"deploy-c1", "view-c1", "deploy-local", "deploy-c2"} {
		e.user("u-"+u, u)
	}
	for user, want := range map[string]int{
		"u-view-c1":      http.StatusForbidden,
		"u-deploy-local": http.StatusForbidden,
		"u-deploy-c2":    http.StatusForbidden,
		"u-deploy-c1":    http.StatusOK,
	} {
		if code, _, body := e.deploy(user, "web", hash); code != want {
			t.Errorf("%s: %d, want %d: %s", user, code, want, body)
		}
	}
	if code, _, body := e.deploy("u-deploy-c1", "fresh", e.planHash(t, "fresh")); code != http.StatusForbidden {
		t.Errorf("cluster role on a stack without target: %d: %s", code, body)
	}
}

func TestSwarmDeployGuards(t *testing.T) {
	e := newSwarmDeployEnv(t)
	for _, name := range []string{"web", "app2"} {
		if _, err := e.mgr.Create(name, "services:\n  app:\n    image: nginx\n", ""); err != nil {
			t.Fatal(err)
		}
	}
	hash := e.planHash(t, "web")

	release, err := e.h.StackLocks.TryLock(stacklock.ClusterKey("c1", "web"), stacklock.OpScale)
	if err != nil {
		t.Fatal(err)
	}
	if code, _, body := e.deploy("root", "web", hash); code != http.StatusConflict || !strings.Contains(body, "stack_busy") {
		t.Fatalf("locked: %d: %s", code, body)
	}
	release()

	release, err = e.h.StackLocks.TryLock(stacklock.TargetKey("web"), stacklock.OpDeploy)
	if err != nil {
		t.Fatal(err)
	}
	if code, _, body := e.deploy("root", "web", hash); code != http.StatusConflict || !strings.Contains(body, "stack_busy") {
		t.Fatalf("deploy elsewhere running: %d: %s", code, body)
	}
	release()

	release, err = e.h.StackLocks.Maintenance(context.Background(), []stacklock.Target{stacklock.Host("local")}, stacklock.OpMaintenance, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if code, _, body := e.deploy("root", "web", hash); code != http.StatusConflict || !strings.Contains(body, "stack_busy") {
		t.Fatalf("manager in maintenance: %d: %s", code, body)
	}
	release()

	now := time.Now()
	if err := e.h.Migrations.Store().Create(context.Background(), &migration.Migration{
		ID: "m1", StackName: "web", SourceHostID: "local", TargetHostID: "a1", Status: migration.StatusSyncing, StartedAt: &now, InitiatedBy: "u",
	}); err != nil {
		t.Fatal(err)
	}
	if code, _, body := e.deploy("root", "web", hash); code != http.StatusConflict || !strings.Contains(body, "migration_active") {
		t.Fatalf("migrating: %d: %s", code, body)
	}
	if len(e.fake.deploys) != 0 {
		t.Fatalf("a refused deploy wrote: %+v", e.fake.deploys)
	}
}

// A write without answer is not sent again; the outcome comes from reading
// the cluster back.
func TestSwarmDeployUnknownOutcome(t *testing.T) {
	tests := []struct {
		name    string
		err     error
		applied bool
		want    int
		outcome string
	}{
		{"applied after all", fmt.Errorf("%w: timed out", host.ErrSwarmWriteUnknown), true, http.StatusOK, swarmOutcomeApplied},
		{"not applied", fmt.Errorf("%w: agent gone", host.ErrSwarmWriteUnknown), false, http.StatusBadGateway, swarmOutcomeUnknown},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newSwarmDeployEnv(t)
			e.fake.err, e.fake.applied = tt.err, tt.applied
			if _, err := e.mgr.Create("web", webStack, "TOKEN=s3cret\n"); err != nil {
				t.Fatal(err)
			}
			code, out, body := e.deploy("root", "web", e.planHash(t, "web"))
			if code != tt.want || out.Outcome != tt.outcome || out.CheckedVia != "local" {
				t.Fatalf("%d: %s", code, body)
			}
			if len(e.fake.deploys) != 1 {
				t.Fatalf("write sent %d times", len(e.fake.deploys))
			}
			if len(out.Services) != 2 {
				t.Fatalf("services %+v", out.Services)
			}
			for _, s := range out.Services {
				if s.Applied == nil || *s.Applied != tt.applied {
					t.Fatalf("service %+v", s)
				}
			}
			d, _ := e.h.Deployments.Get(context.Background(), "web")
			if d == nil || d.TargetKind != stacks.TargetCluster {
				t.Fatalf("deployment %+v: want a cluster target recorded after a write that may have landed", d)
			}
		})
	}
}

func TestSwarmDeployPartialAndNotSent(t *testing.T) {
	e := newSwarmDeployEnv(t)
	if _, err := e.mgr.Create("web", webStack, "TOKEN=s3cret\n"); err != nil {
		t.Fatal(err)
	}
	e.fake.resp = &agents.SwarmDeployResp{
		Services: []agents.SwarmWriteResult{
			{Name: "web_db", ID: "s1", Action: agents.SwarmActionCreated},
			{Name: "web_web", Action: agents.SwarmActionFailed, Error: "no such image"},
		},
		Error: "web_web: no such image",
	}
	code, out, body := e.deploy("root", "web", e.planHash(t, "web"))
	if code != http.StatusBadGateway || out.Outcome != swarmOutcomePartial || !strings.Contains(out.Error, "no such image") {
		t.Fatalf("%d: %s", code, body)
	}

	e.fake.resp, e.fake.err = nil, agents.ErrNotSwarmManager
	if code, _, body := e.deploy("root", "web", e.planHash(t, "web")); code != http.StatusServiceUnavailable {
		t.Fatalf("not a manager: %d: %s", code, body)
	}
	if len(e.fake.deploys) != 2 {
		t.Fatalf("%d writes, want one per deploy", len(e.fake.deploys))
	}
}

// Dependencies must already run on the same cluster.
func TestSwarmDeployDependencies(t *testing.T) {
	e := newSwarmDeployEnv(t)
	e.h.Dependencies = stacks.NewDependencyStore(e.db)
	for _, name := range []string{"web", "db", "cache"} {
		if _, err := e.mgr.Create(name, "services:\n  app:\n    image: nginx\n", ""); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	if err := e.h.Dependencies.Set(ctx, "web", []string{"db"}); err != nil {
		t.Fatal(err)
	}
	hash := e.planHash(t, "web")
	if code, _, body := e.deploy("root", "web", hash); code != http.StatusConflict || !strings.Contains(body, "not deployed to this cluster") {
		t.Fatalf("dependency nowhere: %d: %s", code, body)
	}
	if err := e.h.Deployments.Set(ctx, "db", "local", "deployed"); err != nil {
		t.Fatal(err)
	}
	if code, _, body := e.deploy("root", "web", hash); code != http.StatusConflict || !strings.Contains(body, "runs on host local") {
		t.Fatalf("dependency on a host: %d: %s", code, body)
	}
	if err := e.h.Deployments.SetCluster(ctx, "db", "c1", "deployed"); err != nil {
		t.Fatal(err)
	}
	if code, _, body := e.deploy("root", "web", hash); code != http.StatusOK {
		t.Fatalf("dependency on the cluster: %d: %s", code, body)
	}
}

// A host deploy never pulls a dependency off its Swarm cluster.
func TestHostDeployRefusesClusterDependency(t *testing.T) {
	e := newSwarmDeployEnv(t)
	e.h.Dependencies = stacks.NewDependencyStore(e.db)
	local := &deployHost{recordingHost{id: "local"}}
	e.h.Hosts = host.NewFixedRegistry(local)
	e.router.With(middleware.NewAuth(e.h.Auth), middleware.RequirePerm(rbac.PermStacksDeploy)).Post("/hostdeploy/{name}", e.h.DeployStack)
	for _, name := range []string{"web", "db"} {
		if _, err := e.mgr.Create(name, "services:\n  app:\n    image: nginx\n", ""); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	if err := e.h.Dependencies.Set(ctx, "web", []string{"db"}); err != nil {
		t.Fatal(err)
	}
	if err := e.h.Deployments.SetCluster(ctx, "db", "c1", "deployed"); err != nil {
		t.Fatal(err)
	}
	rr := e.do(http.MethodPost, "/hostdeploy/web", e.login("root").AccessToken, nil)
	if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "runs on a Swarm cluster") {
		t.Fatalf("%d: %s", rr.Code, rr.Body)
	}
}

func (e *swarmDeployEnv) preview(t *testing.T, stack string) swarmPreviewResponse {
	t.Helper()
	rr := e.do(http.MethodGet, "/api/v1/stacks/"+stack+"/swarm-preview?cluster=c1", e.login("root").AccessToken, nil)
	var p swarmPreviewResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &p); err != nil {
		t.Fatalf("preview %d: %s", rr.Code, rr.Body)
	}
	return p
}

const otherHash = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// Services and networks the file no longer has are listed in the preview
// and removed only when the deploy asks for it; objects without
// Dockmesh's marks are never listed.
func TestSwarmDeployPrune(t *testing.T) {
	e := newSwarmDeployEnv(t)
	if _, err := e.mgr.Create("web", webStack, "TOKEN=s3cret\n"); err != nil {
		t.Fatal(err)
	}
	if code, _, body := e.deploy("root", "web", e.planHash(t, "web")); code != http.StatusOK {
		t.Fatalf("first deploy %d: %s", code, body)
	}
	e.fake.extra = []agents.SwarmService{
		{ID: "o1", Name: "web_old", Stack: "web", SpecHash: otherHash},
		{ID: "o2", Name: "web_cli", Stack: "web"},
		{ID: "o3", Name: "api_old", Stack: "api", SpecHash: otherHash},
	}
	e.fake.extraNets = []agents.SwarmNetwork{
		{ID: "n1", Name: "web_back", Stack: "web", Dockmesh: true},
		{ID: "n2", Name: "web_clinet", Stack: "web"},
	}

	p := e.preview(t, "web")
	if p.Prune == nil || strings.Join(p.Prune.Services, ",") != "web_old" || strings.Join(p.Prune.Networks, ",") != "web_back" {
		t.Fatalf("prune %+v", p.Prune)
	}

	code, out, body := e.deploy("root", "web", p.PlanHash)
	if code != http.StatusOK || out.NotPruned == nil || out.Pruned != nil || len(e.fake.removes) != 0 {
		t.Fatalf("deploy without prune %d: %s", code, body)
	}

	code, out, body = e.deployWith("root", "web", swarmDeployRequest{PlanHash: e.preview(t, "web").PlanHash, Prune: true})
	if code != http.StatusOK || out.Pruned == nil || len(e.fake.removes) != 1 {
		t.Fatalf("deploy with prune %d: %s", code, body)
	}
	rm := e.fake.removes[0]
	if rm.Stack != "web" || strings.Join(rm.Services, ",") != "web_old" || strings.Join(rm.Networks, ",") != "web_back" {
		t.Fatalf("remove %+v", rm)
	}

	// A new leftover after the preview changes the plan.
	stale := e.preview(t, "web").PlanHash
	e.fake.extra = append(e.fake.extra, agents.SwarmService{ID: "o4", Name: "web_new", Stack: "web", SpecHash: otherHash})
	if code, _, body := e.deployWith("root", "web", swarmDeployRequest{PlanHash: stale, Prune: true}); code != http.StatusConflict || !strings.Contains(body, "swarm_plan_changed") {
		t.Fatalf("stale prune %d: %s", code, body)
	}
	if len(e.fake.removes) != 1 {
		t.Fatalf("removes %+v", e.fake.removes)
	}
}

// Nothing is pruned after a deploy that did not apply completely.
func TestSwarmDeployPruneOnlyAfterApplied(t *testing.T) {
	e := newSwarmDeployEnv(t)
	if _, err := e.mgr.Create("web", webStack, "TOKEN=s3cret\n"); err != nil {
		t.Fatal(err)
	}
	e.fake.extra = []agents.SwarmService{{ID: "o1", Name: "web_old", Stack: "web", SpecHash: otherHash}}
	p := e.preview(t, "web")
	e.fake.resp = &agents.SwarmDeployResp{
		Services: []agents.SwarmWriteResult{{Name: "web_db", Action: agents.SwarmActionFailed, Error: "no such image"}},
		Error:    "web_db: no such image",
	}
	code, out, body := e.deployWith("root", "web", swarmDeployRequest{PlanHash: p.PlanHash, Prune: true, OverwriteOutside: true})
	if code != http.StatusBadGateway || out.PruneError == "" || out.NotPruned == nil || len(e.fake.removes) != 0 {
		t.Fatalf("%d: %s", code, body)
	}
}

// The files of a stack on a cluster can be edited; the save holds the
// stack's cluster lock.
func TestSwarmStackFilesSave(t *testing.T) {
	e := newSwarmDeployEnv(t)
	e.router.With(middleware.NewAuth(e.h.Auth), e.h.StackScope, middleware.RequirePerm(rbac.PermStacksUpdate)).Put("/api/v1/stacks/{name}", e.h.UpdateStack)
	if _, err := e.mgr.Create("web", webStack, "TOKEN=s3cret\n"); err != nil {
		t.Fatal(err)
	}
	if err := e.h.Deployments.SetCluster(context.Background(), "web", "c1", "deployed"); err != nil {
		t.Fatal(err)
	}
	body := stackRequest{Compose: strings.Replace(webStack, "postgres:17", "postgres:18", 1), Env: "TOKEN=s3cret\n", Force: true}
	if rr := e.do(http.MethodPut, "/api/v1/stacks/web", e.login("root").AccessToken, body); rr.Code != http.StatusOK {
		t.Fatalf("save %d: %s", rr.Code, rr.Body)
	}
	release, err := e.h.StackLocks.TryLock(stacklock.ClusterKey("c1", "web"), stacklock.OpDeploy)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if rr := e.do(http.MethodPut, "/api/v1/stacks/web", e.login("root").AccessToken, body); rr.Code != http.StatusConflict {
		t.Fatalf("save while deploying %d: %s", rr.Code, rr.Body)
	}
}

// When the leftovers can't be read, a deploy without prune still runs and
// one with prune is refused.
func TestSwarmDeployPruneUnknown(t *testing.T) {
	e := newSwarmDeployEnv(t)
	if _, err := e.mgr.Create("web", webStack, "TOKEN=s3cret\n"); err != nil {
		t.Fatal(err)
	}
	e.fake.truncated = true
	p := e.preview(t, "web")
	if p.PruneUnknown == "" || p.Prune != nil || p.PlanHash == "" {
		t.Fatalf("preview %+v", p)
	}
	if code, _, body := e.deployWith("root", "web", swarmDeployRequest{PlanHash: p.PlanHash, Prune: true}); code != http.StatusConflict || !strings.Contains(body, "swarm_prune_unknown") {
		t.Fatalf("prune with unknown leftovers %d: %s", code, body)
	}
	if code, _, body := e.deploy("root", "web", p.PlanHash); code != http.StatusOK {
		t.Fatalf("deploy without prune %d: %s", code, body)
	}
	if len(e.fake.removes) != 0 {
		t.Fatalf("removes %+v", e.fake.removes)
	}
}

// A manager agent that predates the container options never gets a spec
// that uses them: the preview names it and the deploy writes nothing.
func TestSwarmDeployOldManagerAgent(t *testing.T) {
	e := newSwarmDeployEnv(t)
	opts := "services:\n  app:\n    image: nginx\n    user: \"101\"\n    logging:\n      driver: local\n"
	for name, src := range map[string]string{"opts": opts, "plain": "services:\n  app:\n    image: nginx\n"} {
		if _, err := e.mgr.Create(name, src, ""); err != nil {
			t.Fatal(err)
		}
	}
	e.fake.old = map[string]bool{"local": true}

	p := e.preview(t, "opts")
	if p.Deployable || p.PlanHash != "" || len(p.Refusals) != 1 ||
		p.Refusals[0].Message != "Manager agent too old for: logging, user. Update the agent on local." {
		t.Fatalf("preview %+v", p)
	}
	// The agent went back to an old build after the preview.
	e.fake.old = nil
	hash := e.planHash(t, "opts")
	e.fake.old = map[string]bool{"local": true}
	code, _, body := e.deploy("root", "opts", hash)
	if code != http.StatusConflict || !strings.Contains(body, "swarm_agent_too_old") || !strings.Contains(body, "logging, user") {
		t.Fatalf("deploy %d: %s", code, body)
	}
	if len(e.fake.deploys) != 0 {
		t.Fatalf("a refused deploy wrote: %+v", e.fake.deploys)
	}

	// A file without container options still deploys through the old agent.
	if code, _, body := e.deploy("root", "plain", e.planHash(t, "plain")); code != http.StatusOK {
		t.Fatalf("plain deploy %d: %s", code, body)
	}

	e.fake.old = nil
	if code, _, body := e.deploy("root", "opts", hash); code != http.StatusOK {
		t.Fatalf("after the update %d: %s", code, body)
	}
}

func TestManagersForSkipsOldAgents(t *testing.T) {
	f := &fakeSwarm{old: map[string]bool{"m1": true, "m3": true}}
	h := &Handlers{SwarmOps: f}
	req := agents.SwarmDeployReq{Services: []agents.SwarmServiceWrite{{}}}
	req.Services[0].Spec.TaskTemplate.ContainerSpec = &swarm.ContainerSpec{Image: "nginx"}
	if ok, old := h.managersFor(req, []string{"m1", "m2", "m3"}); len(ok) != 3 || old != nil {
		t.Fatalf("plain spec: ok %v old %v", ok, old)
	}
	req.Services[0].Spec.TaskTemplate.ContainerSpec.User = "1"
	ok, old := h.managersFor(req, []string{"m1", "m2", "m3"})
	if fmt.Sprint(ok) != "[m2]" || fmt.Sprint(old) != "[m1 m3]" {
		t.Fatalf("ok %v old %v", ok, old)
	}
}
