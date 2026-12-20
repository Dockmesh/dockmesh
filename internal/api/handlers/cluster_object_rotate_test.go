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
	"github.com/moby/moby/api/types/swarm"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/clusters"
	"github.com/dockmesh/dockmesh/internal/notices"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/stacklock"
	"github.com/dockmesh/dockmesh/internal/swarmconvert"
	"github.com/dockmesh/dockmesh/internal/swarmwrite"
)

// rotSwarm is uiSwarm with the switch frame. A switch of a deployed
// service changes its live spec as the manager would, and moves its use
// of the object to the new version.
type rotSwarm struct {
	*uiSwarm
	smu      sync.Mutex
	switches []agents.SwarmServiceRefsReq
	old      bool
	refsErr  error
}

func (f *rotSwarm) SwarmRotates(string) bool { return !f.old }

func (f *rotSwarm) SwarmService(_ context.Context, _, service string) (agents.SwarmServiceDetail, error) {
	one := uint64(1)
	d := agents.SwarmServiceDetail{SwarmService: agents.SwarmService{ID: service, Mode: "replicated", Replicas: &one}}
	if service == "x-tools" {
		two := uint64(2)
		d.Replicas = &two
	}
	return d, nil
}

func (f *rotSwarm) SwarmServiceRefs(_ context.Context, _ string, req agents.SwarmServiceRefsReq) (agents.SwarmWriteResult, error) {
	f.smu.Lock()
	f.switches = append(f.switches, req)
	f.smu.Unlock()
	if f.refsErr != nil {
		return agents.SwarmWriteResult{}, f.refsErr
	}
	from := map[string]bool{}
	for _, id := range req.FromIDs {
		from[id] = true
	}
	if req.Stack != "" {
		f.mu.Lock()
		prev := f.outside[req.Service]
		f.outside[req.Service] = func(spec *swarm.ServiceSpec) {
			if prev != nil {
				prev(spec)
			}
			next, _ := swarmwrite.SwitchedSpec(*spec, req.Kind, from, req.ToID, req.ToName)
			if req.SpecHash != "" {
				next.Labels = maps.Clone(next.Labels)
				next.Labels[agents.LabelSpecHash] = req.SpecHash
			}
			*spec = next
		}
		f.mu.Unlock()
	}
	f.omu.Lock()
	defer f.omu.Unlock()
	for i := range f.objects.Secrets {
		o := &f.objects.Secrets[i]
		var uses []agents.SwarmObjectUse
		for _, u := range o.UsedBy {
			if u.ServiceID == req.ServiceID && from[o.ID] {
				u.Current, u.Previous = false, true
			}
			if u.Current || u.Previous {
				uses = append(uses, u)
			}
		}
		if o.ID == req.ToID {
			uses = append(uses, agents.SwarmObjectUse{ServiceID: req.ServiceID, Service: req.Service, Stack: req.Stack, Current: true})
		}
		o.UsedBy = uses
	}
	return agents.SwarmWriteResult{Name: req.Service, ID: req.ServiceID, Action: agents.SwarmActionUpdated}, nil
}

func (f *rotSwarm) secretByName(name string) agents.SwarmObject {
	f.omu.Lock()
	defer f.omu.Unlock()
	o, _ := findExact(f.objects.Secrets, name)
	return o
}

func newRotEnv(t *testing.T) (*swarmDeployEnv, *rotSwarm) {
	t.Helper()
	e, u := newUIEnv(t, true)
	f := &rotSwarm{uiSwarm: u}
	e.h.SwarmOps = f
	e.h.Notices = notices.NewService(e.db)
	if e.fake.outside == nil {
		e.fake.outside = map[string]func(*swarm.ServiceSpec){}
	}
	e.router.Group(func(r chi.Router) {
		r.Use(middleware.NewAuth(e.h.Auth))
		r.Use(e.h.ClusterScope)
		r.With(middleware.RequirePerm(rbac.PermSecretsManage)).Post("/api/v1/clusters/{id}/secrets/{name}/rotate/preview", e.h.PreviewClusterSecretRotation)
		r.With(middleware.RequirePerm(rbac.PermSecretsManage)).Post("/api/v1/clusters/{id}/secrets/{name}/rotate", e.h.RotateClusterSecret)
	})
	return e, f
}

// deployTokStack creates secret tok, deploys stack sec using it and lets a
// service outside Dockmesh (tools) use it too.
func deployTokStack(t *testing.T, e *swarmDeployEnv, f *rotSwarm) agents.SwarmObject {
	t.Helper()
	if code, body := e.createObj("secret", clusterObjectCreateRequest{Name: "tok", Value: testSecretValue}); code != http.StatusCreated {
		t.Fatalf("create %d: %s", code, body)
	}
	v1 := f.secretByName("tok_v1")
	if _, err := e.mgr.Create("sec", uiSecretStack, ""); err != nil {
		t.Fatal(err)
	}
	if code, _, body := e.deploy("root", "sec", e.planHash(t, "sec")); code != http.StatusOK {
		t.Fatalf("deploy %d: %s", code, body)
	}
	// The manager fills in the ids of the references.
	e.fake.mu.Lock()
	e.fake.outside["sec_api"] = func(spec *swarm.ServiceSpec) {
		cs := *spec.TaskTemplate.ContainerSpec
		cs.Secrets = slices.Clone(cs.Secrets)
		for i, r := range cs.Secrets {
			x := *r
			if x.SecretName == "tok_v1" {
				x.SecretID = v1.ID
			}
			cs.Secrets[i] = &x
		}
		spec.TaskTemplate.ContainerSpec = &cs
	}
	e.fake.extra = append(e.fake.extra, agents.SwarmService{ID: "x-tools", Name: "tools"})
	e.fake.mu.Unlock()
	f.setUsers("tok_v1",
		agents.SwarmObjectUse{ServiceID: "s-sec_api", Service: "sec_api", Stack: "sec", Current: true, Target: "tok"},
		agents.SwarmObjectUse{ServiceID: "x-tools", Service: "tools", Current: true, Target: "tok"})
	return v1
}

func (e *swarmDeployEnv) rotatePreview(t *testing.T, user string, retry bool) (int, rotatePreview, string) {
	t.Helper()
	code, body := e.objAction(user, http.MethodPost, "secrets/tok/rotate/preview", map[string]bool{"retry": retry})
	var p rotatePreview
	_ = json.Unmarshal([]byte(body), &p)
	return code, p, body
}

func (e *swarmDeployEnv) rotate(t *testing.T, user string, req rotateRequest) (int, rotateResponse, string) {
	t.Helper()
	code, body := e.objAction(user, http.MethodPost, "secrets/tok/rotate", req)
	var out rotateResponse
	_ = json.Unmarshal([]byte(body), &out)
	return code, out, body
}

func TestClusterSecretRotate(t *testing.T) {
	e, f := newRotEnv(t)
	v1 := deployTokStack(t, e, f)
	const newValue = "rotated-swarm-value-2"

	code, p, body := e.rotatePreview(t, "root", false)
	if code != http.StatusOK || p.FromSwarmName != "tok_v1" || p.ToSwarmName != "tok_v2" || p.Hash == "" {
		t.Fatalf("preview %d: %s", code, body)
	}
	if len(p.Consumers) != 2 {
		t.Fatalf("consumers %+v", p.Consumers)
	}
	api, tools := p.Consumers[0], p.Consumers[1]
	if api.Service != "sec_api" || !api.Dockmesh || api.Stack != "sec" || api.Version != 1 || !api.Gap {
		t.Fatalf("api consumer %+v", api)
	}
	if tools.Service != "tools" || tools.Dockmesh || tools.Gap {
		t.Fatalf("tools consumer %+v", tools)
	}

	if code, _, body := e.rotate(t, "root", rotateRequest{Value: newValue, Confirm: "stale"}); code != http.StatusConflict || !strings.Contains(body, "rotation_changed") {
		t.Fatalf("stale confirm %d: %s", code, body)
	}
	if code, _, body := e.rotate(t, "root", rotateRequest{Value: newValue, Confirm: p.Hash, Switch: []string{"s-sec_api"}}); code != http.StatusBadRequest {
		t.Fatalf("ticking a Dockmesh service %d: %s", code, body)
	}
	if len(f.creates) != 1 {
		t.Fatalf("a refused rotation created %v", f.creates[1:])
	}

	code, out, body := e.rotate(t, "root", rotateRequest{Value: newValue, Confirm: p.Hash})
	if code != http.StatusOK || out.Version != 2 || out.SwarmName != "tok_v2" || !out.Rolling {
		t.Fatalf("rotate %d: %s", code, body)
	}
	if len(out.Results) != 2 || out.Results[0].Result != agents.SwarmActionUpdated || out.Results[1].Result != rotateSkipped {
		t.Fatalf("results %+v", out.Results)
	}
	if c := f.creates[len(f.creates)-1]; c.Name != "tok_v2" || string(c.Data) != newValue || c.Labels[agents.LabelDockmeshVersion] != "2" {
		t.Fatalf("create %+v", c.Name)
	}
	if len(f.switches) != 1 {
		t.Fatalf("switches %+v", f.switches)
	}
	v2 := f.secretByName("tok_v2")
	sw := f.switches[0]
	if sw.Service != "sec_api" || sw.Stack != "sec" || sw.ToID != v2.ID || !slices.Equal(sw.FromIDs, []string{v1.ID}) || sw.SpecHash == "" {
		t.Fatalf("switch %+v", sw)
	}

	// The switched service keeps matching its spec-hash label, and the
	// file now resolves to the same version: nothing changed outside.
	pv := e.preview(t, "sec")
	if len(pv.ChangedOutside) != 0 || pv.ChangedOutsideFile {
		t.Fatalf("changed outside after the rotation: %+v", pv.ChangedOutside)
	}
	e.fake.mu.Lock()
	svcs, nets := e.fake.live()
	e.fake.mu.Unlock()
	live := svcs[slices.IndexFunc(svcs, func(s swarm.Service) bool { return s.Spec.Name == "sec_api" })]
	if got := swarmconvert.SpecHash(live.Spec, swarmNetNames("sec", nets)); got != live.Spec.Labels[agents.LabelSpecHash] {
		t.Fatalf("live hash %s, label %s", got, live.Spec.Labels[agents.LabelSpecHash])
	}
	ref := live.Spec.TaskTemplate.ContainerSpec.Secrets[0]
	if ref.SecretName != "tok_v2" || ref.File.Name != "tok" {
		t.Fatalf("live ref %+v", ref)
	}

	// tools still uses v1: the list shows the rotation as rolling and v1
	// as the old version; v1 stays.
	var list clusterObjectsResponse
	e.getJSON("root", "/api/v1/clusters/c1/secrets", &list)
	var active, old *clusterObject
	for i := range list.Objects {
		switch list.Objects[i].Name {
		case "tok_v2":
			active = &list.Objects[i]
		case "tok_v1":
			old = &list.Objects[i]
		}
	}
	if active == nil || active.Rolling == nil || active.Rolling.Version != 2 || active.Rolling.Switched != 1 || !slices.Equal(active.Rolling.Behind, []string{"tools"}) {
		t.Fatalf("active row %+v", active)
	}
	if old == nil || !old.Retiring {
		t.Fatalf("old row %+v", old)
	}
	if slices.ContainsFunc(f.removes, func(r agents.UIObjectRemoveReq) bool { return r.Name == "tok_v1" }) {
		t.Fatal("v1 was removed while tools uses it")
	}

	// Retry with tools ticked switches it; nothing else is sent again.
	_, p, _ = e.rotatePreview(t, "root", true)
	if len(p.Consumers) != 1 || p.Consumers[0].Service != "tools" {
		t.Fatalf("retry preview %+v", p.Consumers)
	}
	code, out, body = e.rotate(t, "root", rotateRequest{Retry: true, Confirm: p.Hash, Switch: []string{"x-tools"}})
	if code != http.StatusOK || out.Rolling || len(out.Results) != 1 || out.Results[0].Result != agents.SwarmActionUpdated {
		t.Fatalf("retry %d: %s", code, body)
	}
	if last := f.switches[len(f.switches)-1]; last.Service != "tools" || last.Stack != "" || last.SpecHash != "" {
		t.Fatalf("tools switch %+v", last)
	}
	if len(f.creates) != 2 {
		t.Fatalf("a retry created %v", f.creates[2:])
	}

	// Once no spec names v1, the next rotation removes it and erases its
	// value; v2 stays as what a rollback returns to.
	f.setUsers("tok_v1")
	f.setUsers("tok_v2",
		agents.SwarmObjectUse{ServiceID: "s-sec_api", Service: "sec_api", Stack: "sec", Current: true},
		agents.SwarmObjectUse{ServiceID: "x-tools", Service: "tools", Current: true})
	_, p, _ = e.rotatePreview(t, "root", false)
	if code, out, body = e.rotate(t, "root", rotateRequest{Value: "third-value", Confirm: p.Hash, Switch: []string{"x-tools"}}); code != http.StatusOK || out.Version != 3 || out.Rolling {
		t.Fatalf("third rotation %d: %s", code, body)
	}
	if !slices.ContainsFunc(f.removes, func(r agents.UIObjectRemoveReq) bool { return r.Name == "tok_v1" }) {
		t.Fatalf("v1 not removed: %+v", f.removes)
	}
	if slices.ContainsFunc(f.removes, func(r agents.UIObjectRemoveReq) bool { return r.Name == "tok_v2" }) {
		t.Fatal("v2 removed while it is the previous spec's")
	}
	stored, err := e.h.SwarmObjects.Get(context.Background(), "c1", "secret", "tok")
	if err != nil {
		t.Fatal(err)
	}
	if a, _ := stored.Active(); a.Version != 3 || len(stored.Retiring()) != 1 || stored.Retiring()[0].Version != 2 {
		t.Fatalf("stored versions %+v", stored.Versions)
	}
	var erased string
	if err := e.db.QueryRow(`SELECT value_sealed FROM swarm_object_versions WHERE version = 1`).Scan(&erased); err != nil || erased != "" {
		t.Fatalf("v1 value %q %v", erased, err)
	}

	audit := e.auditText(t)
	for _, want := range []string{"cluster.secret_rotate tok", `"to_version":2`, `"skipped":["tools"]`, "cluster.secret_remove tok_v1"} {
		if !strings.Contains(audit, want) {
			t.Fatalf("audit lacks %q:\n%s", want, audit)
		}
	}
	for _, v := range []string{testSecretValue, newValue, "third-value"} {
		if strings.Contains(audit, v) {
			t.Fatalf("audit holds a value: %s", audit)
		}
	}
}

func TestClusterSecretRotateRefusals(t *testing.T) {
	e, f := newRotEnv(t)
	deployTokStack(t, e, f)
	_, p, _ := e.rotatePreview(t, "root", false)

	f.old = true
	if code, _, body := e.rotate(t, "root", rotateRequest{Value: "x", Confirm: p.Hash}); code != http.StatusServiceUnavailable || !strings.Contains(body, "agent_too_old") {
		t.Fatalf("old agent %d: %s", code, body)
	}
	if code, _, body := e.rotatePreview(t, "root", false); code != http.StatusServiceUnavailable {
		t.Fatalf("old agent preview %d: %s", code, body)
	}
	f.old = false
	if len(f.creates) != 1 {
		t.Fatalf("refused rotation created %v", f.creates[1:])
	}

	if code, _, body := e.rotate(t, "root", rotateRequest{Confirm: p.Hash}); code != http.StatusBadRequest {
		t.Fatalf("empty value %d: %s", code, body)
	}
	if code, _, body := e.rotate(t, "root", rotateRequest{Retry: true, Value: "x", Confirm: p.Hash}); code != http.StatusBadRequest {
		t.Fatalf("retry with a value %d: %s", code, body)
	}

	// The Swarm refuses the new version: the stored rotation is undone.
	f.writeErr = agents.ErrSwarmWriteRefused
	if code, _, body := e.rotate(t, "root", rotateRequest{Value: "x", Confirm: p.Hash}); code != http.StatusConflict {
		t.Fatalf("refused create %d: %s", code, body)
	}
	f.writeErr = nil
	stored, _ := e.h.SwarmObjects.Get(context.Background(), "c1", "secret", "tok")
	if a, _ := stored.Active(); a.Version != 1 || len(stored.Versions) != 1 {
		t.Fatalf("versions after a refused create %+v", stored.Versions)
	}
	if n, _ := e.h.SwarmObjects.NextVersion(context.Background(), stored); n != 2 {
		t.Fatalf("next version %d", n)
	}

	// A stack busy with a deploy keeps its service on the old version.
	release, err := e.h.StackLocks.TryLock(stacklock.ClusterKey("c1", "sec"), stacklock.OpDeploy)
	if err != nil {
		t.Fatal(err)
	}
	code, out, body := e.rotate(t, "root", rotateRequest{Value: "x", Confirm: p.Hash})
	release()
	if code != http.StatusOK || !out.Rolling || out.Results[0].Result != agents.SwarmActionBusy {
		t.Fatalf("busy stack %d: %s", code, body)
	}
	if len(f.switches) != 0 {
		t.Fatalf("switched a busy stack: %+v", f.switches)
	}

	// A switch the manager refuses is reported per service; Retry later.
	f.refsErr = fmt.Errorf("%w: service sec_api is gone or was replaced", agents.ErrSwarmWriteRefused)
	_, p, _ = e.rotatePreview(t, "root", true)
	code, retry, body := e.rotate(t, "root", rotateRequest{Retry: true, Confirm: p.Hash})
	f.refsErr = nil
	if code != http.StatusOK || !retry.Rolling || retry.Results[0].Result != agents.SwarmActionFailed || !strings.Contains(retry.Results[0].Error, "gone or was replaced") {
		t.Fatalf("refused switch %d: %s", code, body)
	}

	// A version replaced outside Dockmesh is neither pushed over nor
	// switched to.
	f.omu.Lock()
	for i := range f.objects.Secrets {
		if f.objects.Secrets[i].Name == out.SwarmName {
			f.objects.Secrets[i].ID = objID('z')
		}
	}
	f.omu.Unlock()
	if code, body := e.objAction("root", http.MethodPost, "secrets/tok/push", nil); code != http.StatusConflict || !strings.Contains(body, "swarm_object_replaced") {
		t.Fatalf("push over a replaced version %d: %s", code, body)
	}
	_, p, _ = e.rotatePreview(t, "root", true)
	if code, _, body := e.rotate(t, "root", rotateRequest{Retry: true, Confirm: p.Hash}); code != http.StatusConflict || !strings.Contains(body, "swarm_object_replaced") {
		t.Fatalf("retry to a replaced version %d: %s", code, body)
	}

	// Without the active version in the Swarm a retry has nothing to
	// switch to.
	f.omu.Lock()
	f.dropLocked(agents.SwarmObjectSecret, out.SwarmName)
	f.omu.Unlock()
	_, p, _ = e.rotatePreview(t, "root", true)
	if code, _, body := e.rotate(t, "root", rotateRequest{Retry: true, Confirm: p.Hash}); code != http.StatusConflict || !strings.Contains(body, "swarm_object_missing") {
		t.Fatalf("retry without the active version %d: %s", code, body)
	}
}

func TestClusterSecretRotateRoles(t *testing.T) {
	e, f := newRotEnv(t)
	deployTokStack(t, e, f)
	_, p, _ := e.rotatePreview(t, "root", false)
	e.role("c1-view", []rbac.Perm{rbac.PermSecretsView, rbac.PermStacksView}, rbac.Scope{Type: rbac.ScopeCluster, Host: "c1"})
	e.user("viewer1", "c1-view")
	e.role("c1-manage", []rbac.Perm{rbac.PermSecretsManage, rbac.PermSecretsView}, rbac.Scope{Type: rbac.ScopeCluster, Host: "c1"})
	e.user("manager1", "c1-manage")
	e.role("host-manage", []rbac.Perm{rbac.PermSecretsManage, rbac.PermSecretsView, rbac.PermStacksView}, rbac.Scope{Type: rbac.ScopeHost, Host: "local"})
	e.user("hostadmin", "host-manage")
	for _, u := range []string{"viewer1", "hostadmin"} {
		if code, _, body := e.rotatePreview(t, u, false); code != http.StatusForbidden {
			t.Fatalf("%s preview %d: %s", u, code, body)
		}
		if code, _, body := e.rotate(t, u, rotateRequest{Value: "x", Confirm: p.Hash}); code != http.StatusForbidden {
			t.Fatalf("%s rotate %d: %s", u, code, body)
		}
	}
	// Without stacks.view the services are counted, not named, and only
	// the Dockmesh ones are switched.
	code, hp, body := e.rotatePreview(t, "manager1", false)
	if code != http.StatusOK || len(hp.Consumers) != 0 || hp.HiddenConsumers != 2 || hp.Hash != p.Hash {
		t.Fatalf("hidden preview %d: %s", code, body)
	}
	release, err := e.h.StackLocks.TryLock(stacklock.ClusterKey("c1", "sec"), stacklock.OpDeploy)
	if err != nil {
		t.Fatal(err)
	}
	code, out, body := e.rotate(t, "manager1", rotateRequest{Value: "x", Confirm: hp.Hash})
	release()
	if code != http.StatusOK || strings.Contains(body, "sec_api") || strings.Contains(body, `"stack"`) || strings.Contains(body, "stack sec") || strings.Contains(body, "tools") {
		t.Fatalf("hidden rotate %d: %s", code, body)
	}
	if len(out.Results) != 2 || out.Results[0].Result != agents.SwarmActionBusy || out.Results[1].Result != rotateSkipped {
		t.Fatalf("results %+v", out.Results)
	}
}

func TestClusterObjectMissingNotice(t *testing.T) {
	e, f := newRotEnv(t)
	if code, body := e.createObj("secret", clusterObjectCreateRequest{Name: "tok", Value: testSecretValue}); code != http.StatusCreated {
		t.Fatalf("create %d: %s", code, body)
	}
	key := objectMissingKey("c1", "secret", "tok")
	open := func() bool {
		keys, err := e.h.Notices.OpenKeys(context.Background(), clusters.ObjectMissingPrefix("c1"))
		if err != nil {
			t.Fatal(err)
		}
		return slices.Contains(keys, key)
	}
	e.h.RefreshSwarmObjectNotices(context.Background(), "c1", "local")
	if open() {
		t.Fatal("notice open while the secret is in the Swarm")
	}
	f.omu.Lock()
	f.dropLocked(agents.SwarmObjectSecret, "tok_v1")
	f.omu.Unlock()
	e.h.RefreshSwarmObjectNotices(context.Background(), "c1", "local")
	if !open() {
		t.Fatal("no notice for the missing secret")
	}
	ofKey := func() []notices.Notice {
		list, err := e.h.Notices.Open(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		var out []notices.Notice
		for _, n := range list {
			if n.Key == key {
				out = append(out, n)
			}
		}
		return out
	}
	first := ofKey()
	if len(first) != 1 || !strings.Contains(first[0].Title, "tok") || strings.Contains(first[0].Body, testSecretValue) {
		t.Fatalf("notice %+v", first)
	}
	// Every reconcile refreshes: an open notice stays the same one.
	e.h.RefreshSwarmObjectNotices(context.Background(), "c1", "local")
	if again := ofKey(); len(again) != 1 || again[0].ID != first[0].ID || !again[0].CreatedAt.Equal(first[0].CreatedAt) {
		t.Fatalf("notice churned: %+v then %+v", first, again)
	}
	if code, body := e.objAction("root", http.MethodPost, "secrets/tok/push", nil); code != http.StatusOK {
		t.Fatalf("push %d: %s", code, body)
	}
	var objs clusterObjectsResponse
	e.getJSON("root", "/api/v1/clusters/c1/secrets", &objs)
	if open() {
		t.Fatal("notice still open after the push")
	}
	f.omu.Lock()
	f.dropLocked(agents.SwarmObjectSecret, "tok_v1")
	f.omu.Unlock()
	e.getJSON("root", "/api/v1/clusters/c1/secrets", &objs)
	if !open() {
		t.Fatal("the list read did not raise the notice")
	}
	if code, body := e.objAction("root", http.MethodDelete, "secrets/tok", nil); code != http.StatusNoContent {
		t.Fatalf("delete %d: %s", code, body)
	}
	e.h.RefreshSwarmObjectNotices(context.Background(), "c1", "local")
	if open() {
		t.Fatal("notice open for a deleted secret")
	}
}

// Every service of a stack that uses the secret switches in one rotation,
// although the stack stays locked while the first one rolls out.
func TestClusterSecretRotateSwitchesWholeStack(t *testing.T) {
	e, f := newRotEnv(t)
	e.h.swarmNoGrace = false
	if code, body := e.createObj("secret", clusterObjectCreateRequest{Name: "tok", Value: testSecretValue}); code != http.StatusCreated {
		t.Fatalf("create %d: %s", code, body)
	}
	v1 := f.secretByName("tok_v1")
	const two = "services:\n  api:\n    image: registry.example/api:1\n    secrets: [tok]\n  worker:\n    image: registry.example/api:1\n    secrets: [tok]\nsecrets:\n  tok:\n    external: true\n"
	if _, err := e.mgr.Create("sec", two, ""); err != nil {
		t.Fatal(err)
	}
	if code, _, body := e.deploy("root", "sec", e.planHash(t, "sec")); code != http.StatusOK {
		t.Fatalf("deploy %d: %s", code, body)
	}
	fill := func(spec *swarm.ServiceSpec) {
		cs := *spec.TaskTemplate.ContainerSpec
		cs.Secrets = slices.Clone(cs.Secrets)
		for i, r := range cs.Secrets {
			x := *r
			if x.SecretName == "tok_v1" {
				x.SecretID = v1.ID
			}
			cs.Secrets[i] = &x
		}
		spec.TaskTemplate.ContainerSpec = &cs
	}
	e.fake.mu.Lock()
	e.fake.outside["sec_api"], e.fake.outside["sec_worker"] = fill, fill
	e.fake.mu.Unlock()
	f.setUsers("tok_v1",
		agents.SwarmObjectUse{ServiceID: "s-sec_api", Service: "sec_api", Stack: "sec", Current: true},
		agents.SwarmObjectUse{ServiceID: "s-sec_worker", Service: "sec_worker", Stack: "sec", Current: true})
	waitUnlocked := func() {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for {
			release, err := e.h.StackLocks.TryLock(stacklock.ClusterKey("c1", "sec"), stacklock.OpDeploy)
			if err == nil {
				release()
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("the stack stayed locked after the rollout")
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	// The deploy holds the stack for its own rollout first.
	waitUnlocked()
	_, p, body := e.rotatePreview(t, "root", false)
	if len(p.Consumers) != 2 || !p.Consumers[0].Dockmesh || !p.Consumers[1].Dockmesh {
		t.Fatalf("preview %s", body)
	}
	code, out, body := e.rotate(t, "root", rotateRequest{Value: "new-value", Confirm: p.Hash})
	if code != http.StatusOK || out.Rolling || len(out.Results) != 2 {
		t.Fatalf("rotate %d: %s", code, body)
	}
	for _, r := range out.Results {
		if r.Result != agents.SwarmActionUpdated {
			t.Fatalf("results %+v", out.Results)
		}
	}
	// The stack's lock is held through the rollout, then freed.
	if _, err := e.h.StackLocks.TryLock(stacklock.ClusterKey("c1", "sec"), stacklock.OpDeploy); err == nil {
		t.Fatal("the stack was not held during the rollout")
	}
	waitUnlocked()
}
