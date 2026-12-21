package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/api/types/system"
	"github.com/moby/moby/client"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/swarmread"
	"github.com/dockmesh/dockmesh/internal/swarmwrite"
)

// memManager is a Swarm manager's daemon in memory. Like the real one it
// moves a service's spec to its previous spec on every update, refuses to
// remove a secret or config that a current spec uses, and reports a changed
// service as updating until settle. It reports the update at once, without the
// moment a real manager needs to start it.
type memManager struct {
	client.APIClient

	mu       sync.Mutex
	seq      int
	services []swarm.Service
	networks []network.Summary
	secrets  []swarm.Secret
	configs  []swarm.Config
}

func (d *memManager) nextID() string {
	d.seq++
	return fmt.Sprintf("%025d", d.seq)
}

// hasLabels applies the label filters of f. The callers check names and
// ids themselves, as the daemon's filters match prefixes.
func hasLabels(f client.Filters, labels map[string]string) bool {
	for kv := range f.Clone()["label"] {
		k, v, _ := strings.Cut(kv, "=")
		if labels[k] != v {
			return false
		}
	}
	return true
}

func (d *memManager) Info(context.Context, client.InfoOptions) (client.SystemInfoResult, error) {
	sw := swarm.Info{LocalNodeState: swarm.LocalNodeStateActive, ControlAvailable: true}
	return client.SystemInfoResult{Info: system.Info{Swarm: sw}}, nil
}

func (d *memManager) ServiceList(_ context.Context, o client.ServiceListOptions) (client.ServiceListResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out client.ServiceListResult
	for _, s := range d.services {
		if hasLabels(o.Filters, s.Spec.Labels) {
			out.Items = append(out.Items, s)
		}
	}
	return out, nil
}

func (d *memManager) ServiceInspect(_ context.Context, id string, _ client.ServiceInspectOptions) (client.ServiceInspectResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, s := range d.services {
		if s.ID == id {
			return client.ServiceInspectResult{Service: s}, nil
		}
	}
	return client.ServiceInspectResult{}, cerrdefs.ErrNotFound
}

// stored is spec as the daemon keeps it: image pinned, networks by id, the
// replica count filled in.
func (d *memManager) stored(spec swarm.ServiceSpec) swarm.ServiceSpec {
	cs := *spec.TaskTemplate.ContainerSpec
	if !strings.Contains(cs.Image, "@") {
		cs.Image += "@sha256:" + strings.Repeat("d", 64)
	}
	spec.TaskTemplate.ContainerSpec = &cs
	spec.TaskTemplate.Networks = slices.Clone(spec.TaskTemplate.Networks)
	for i, a := range spec.TaskTemplate.Networks {
		for _, n := range d.networks {
			if n.Name == a.Target {
				spec.TaskTemplate.Networks[i].Target = n.ID
			}
		}
	}
	if r := spec.Mode.Replicated; r != nil && r.Replicas == nil {
		one := uint64(1)
		spec.Mode.Replicated = &swarm.ReplicatedService{Replicas: &one}
	}
	return spec
}

func (d *memManager) ServiceCreate(_ context.Context, o client.ServiceCreateOptions) (client.ServiceCreateResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	s := swarm.Service{ID: d.nextID(), Spec: d.stored(o.Spec)}
	s.Version.Index = 1
	d.services = append(d.services, s)
	return client.ServiceCreateResult{ID: s.ID}, nil
}

func (d *memManager) ServiceUpdate(_ context.Context, id string, o client.ServiceUpdateOptions) (client.ServiceUpdateResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i := range d.services {
		s := &d.services[i]
		if s.ID != id {
			continue
		}
		if s.Version.Index != o.Version.Index {
			return client.ServiceUpdateResult{}, fmt.Errorf("update out of sequence")
		}
		prev, next := s.Spec, d.stored(o.Spec)
		s.PreviousSpec, s.Spec, s.UpdateStatus = &prev, next, nil
		s.Version.Index++
		if !reflect.DeepEqual(prev.TaskTemplate, next.TaskTemplate) {
			s.UpdateStatus = &swarm.UpdateStatus{State: swarm.UpdateStateUpdating}
		}
		return client.ServiceUpdateResult{}, nil
	}
	return client.ServiceUpdateResult{}, cerrdefs.ErrNotFound
}

func (d *memManager) NetworkList(_ context.Context, o client.NetworkListOptions) (client.NetworkListResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return client.NetworkListResult{Items: slices.Clone(d.networks)}, nil
}

func (d *memManager) NetworkCreate(_ context.Context, name string, o client.NetworkCreateOptions) (client.NetworkCreateResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := network.Network{ID: d.nextID(), Name: name, Scope: "swarm", Driver: o.Driver, Labels: o.Labels}
	d.networks = append(d.networks, network.Summary{Network: n})
	return client.NetworkCreateResult{ID: n.ID}, nil
}

func (d *memManager) SecretList(_ context.Context, o client.SecretListOptions) (client.SecretListResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out client.SecretListResult
	for _, s := range d.secrets {
		if hasLabels(o.Filters, s.Spec.Labels) {
			out.Items = append(out.Items, s)
		}
	}
	return out, nil
}

func (d *memManager) ConfigList(_ context.Context, o client.ConfigListOptions) (client.ConfigListResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out client.ConfigListResult
	for _, c := range d.configs {
		if hasLabels(o.Filters, c.Spec.Labels) {
			out.Items = append(out.Items, c)
		}
	}
	return out, nil
}

func (d *memManager) SecretCreate(_ context.Context, o client.SecretCreateOptions) (client.SecretCreateResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if slices.ContainsFunc(d.secrets, func(s swarm.Secret) bool { return s.Spec.Name == o.Spec.Name }) {
		return client.SecretCreateResult{}, fmt.Errorf("secret %s already exists", o.Spec.Name)
	}
	s := swarm.Secret{ID: d.nextID(), Spec: o.Spec}
	s.Spec.Data = nil
	d.secrets = append(d.secrets, s)
	return client.SecretCreateResult{ID: s.ID}, nil
}

func (d *memManager) ConfigCreate(_ context.Context, o client.ConfigCreateOptions) (client.ConfigCreateResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if slices.ContainsFunc(d.configs, func(c swarm.Config) bool { return c.Spec.Name == o.Spec.Name }) {
		return client.ConfigCreateResult{}, fmt.Errorf("config %s already exists", o.Spec.Name)
	}
	c := swarm.Config{ID: d.nextID(), Spec: o.Spec}
	d.configs = append(d.configs, c)
	return client.ConfigCreateResult{ID: c.ID}, nil
}

func (d *memManager) SecretRemove(_ context.Context, id string, _ client.SecretRemoveOptions) (client.SecretRemoveResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, s := range d.services {
		if slices.ContainsFunc(s.Spec.TaskTemplate.ContainerSpec.Secrets, func(r *swarm.SecretReference) bool { return r.SecretID == id }) {
			return client.SecretRemoveResult{}, fmt.Errorf("secret is in use by the following service: %s", s.Spec.Name)
		}
	}
	d.secrets = slices.DeleteFunc(d.secrets, func(s swarm.Secret) bool { return s.ID == id })
	return client.SecretRemoveResult{}, nil
}

func (d *memManager) ConfigRemove(_ context.Context, id string, _ client.ConfigRemoveOptions) (client.ConfigRemoveResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, s := range d.services {
		if slices.ContainsFunc(s.Spec.TaskTemplate.ContainerSpec.Configs, func(r *swarm.ConfigReference) bool { return r.ConfigID == id }) {
			return client.ConfigRemoveResult{}, fmt.Errorf("config is in use by the following service: %s", s.Spec.Name)
		}
	}
	d.configs = slices.DeleteFunc(d.configs, func(c swarm.Config) bool { return c.ID == id })
	return client.ConfigRemoveResult{}, nil
}

// settle ends every rollout with state.
func (d *memManager) settle(state swarm.UpdateState) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i := range d.services {
		s := &d.services[i]
		if s.UpdateStatus == nil || s.UpdateStatus.State == swarm.UpdateStateCompleted {
			continue
		}
		// Swarm's automatic rollback returns to the previous spec and drops it.
		if state == swarm.UpdateStateRollbackCompleted && s.PreviousSpec != nil {
			s.Spec, s.PreviousSpec = *s.PreviousSpec, nil
		}
		s.UpdateStatus = &swarm.UpdateStatus{State: state}
	}
}

// names lists the secrets and configs whose name starts with prefix,
// oldest first.
func (d *memManager) names(prefix string) []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []string
	for _, s := range d.secrets {
		if strings.HasPrefix(s.Spec.Name, prefix) {
			out = append(out, s.Spec.Name)
		}
	}
	for _, c := range d.configs {
		if strings.HasPrefix(c.Spec.Name, prefix) {
			out = append(out, c.Spec.Name)
		}
	}
	return out
}

// used is the secret or config names starting with prefix that service's
// current and previous spec reference, current first.
func (d *memManager) used(service, prefix string) []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []string
	add := func(name string) {
		if strings.HasPrefix(name, prefix) && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	for _, s := range d.services {
		if s.Spec.Name != service {
			continue
		}
		for _, spec := range []*swarm.ServiceSpec{&s.Spec, s.PreviousSpec} {
			if spec == nil {
				continue
			}
			for _, r := range spec.TaskTemplate.ContainerSpec.Secrets {
				add(r.SecretName)
			}
			for _, r := range spec.TaskTemplate.ContainerSpec.Configs {
				add(r.ConfigName)
			}
		}
	}
	return out
}

// memSwarm answers the server's Swarm frames with the agent's own code
// against a memManager.
type memSwarm struct {
	*fakeSwarm
	d *memManager
}

func (m *memSwarm) SwarmDeploy(ctx context.Context, _ string, req agents.SwarmDeployReq) (agents.SwarmDeployResp, error) {
	return swarmwrite.Deploy(ctx, m.d, req)
}

func (m *memSwarm) SwarmCollectObjects(ctx context.Context, _ string, req agents.SwarmObjectsGCReq) (agents.SwarmObjectsGCResp, error) {
	return swarmwrite.CollectObjects(ctx, m.d, req)
}

func (m *memSwarm) SwarmExport(ctx context.Context, _ string, req agents.SwarmExportReq) (agents.SwarmExportResp, error) {
	return swarmwrite.Export(ctx, m.d, req)
}

func (m *memSwarm) SwarmRotates(string) bool { return true }

func (m *memSwarm) SwarmServiceRefs(ctx context.Context, _ string, req agents.SwarmServiceRefsReq) (agents.SwarmWriteResult, error) {
	return swarmwrite.SwitchRefs(ctx, m.d, req)
}

func (m *memSwarm) SwarmObjectCreate(ctx context.Context, _ string, req agents.UIObjectCreateReq) (agents.UIObjectCreateResp, error) {
	return swarmwrite.ObjectCreate(ctx, m.d, req)
}

func (m *memSwarm) SwarmObjectRemove(ctx context.Context, _ string, req agents.UIObjectRemoveReq) (agents.UIObjectRemoveResp, error) {
	return swarmwrite.ObjectRemove(ctx, m.d, req)
}

func readFrame[T any](ctx context.Context, d *memManager, frame string, payload any) (T, error) {
	var out T
	body, err := json.Marshal(payload)
	if err != nil {
		return out, err
	}
	res, err := swarmread.Read(ctx, d, frame, body)
	if err != nil {
		return out, err
	}
	return res.(T), nil
}

func (m *memSwarm) SwarmServices(ctx context.Context, _ string) (agents.SwarmServicesResp, error) {
	return readFrame[agents.SwarmServicesResp](ctx, m.d, agents.FrameReqSwarmServices, nil)
}

func (m *memSwarm) SwarmNetworks(ctx context.Context, _ string) (agents.SwarmNetworksResp, error) {
	return readFrame[agents.SwarmNetworksResp](ctx, m.d, agents.FrameReqSwarmNetworks, nil)
}

func (m *memSwarm) SwarmService(ctx context.Context, _, service string) (agents.SwarmServiceDetail, error) {
	return readFrame[agents.SwarmServiceDetail](ctx, m.d, agents.FrameReqSwarmServiceInspect, agents.ResourceIDReq{ID: service})
}

func (m *memSwarm) SwarmObjects(ctx context.Context, _ string) (agents.SwarmObjectsResp, error) {
	res, err := swarmread.Objects(ctx, m.d, agents.FrameReqSwarmObjects, nil)
	if err != nil {
		return agents.SwarmObjectsResp{}, err
	}
	return res.(agents.SwarmObjectsResp), nil
}

func newMemEnv(t *testing.T) (*swarmDeployEnv, *memManager) {
	t.Helper()
	e, _ := newRotEnv(t)
	d := &memManager{}
	e.h.SwarmOps = &memSwarm{fakeSwarm: e.fake, d: d}
	oldPoll := swarmUpdatePoll
	swarmUpdatePoll = 5 * time.Millisecond
	t.Cleanup(func() {
		d.settle(swarm.UpdateStateCompleted)
		waitHolds(t, e)
		swarmUpdatePoll = oldPoll
	})
	return e, d
}

// waitHolds waits until no request still follows a rollout.
func waitHolds(t *testing.T, e *swarmDeployEnv) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		held := false
		e.h.swarmHolds.Range(func(any, any) bool { held = true; return false })
		if !held {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("a rollout is still being followed")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// dropHolds ends the following of every rollout without the cleanup at its
// end, as a server restart does.
func dropHolds(t *testing.T, e *swarmDeployEnv) {
	t.Helper()
	e.h.swarmHolds.Range(func(_, v any) bool { v.(*swarmHold).cancel(); return true })
	waitHolds(t, e)
}

const versionStack = `services:
  api:
    image: registry.example/api:1
    secrets: [db_pw]
    configs: [motd]
secrets:
  db_pw:
    environment: DB_PW
configs:
  motd:
    content: hello ${GREETING}
`

// deployValue deploys stack sec with the nth value of its secret and config.
func deployValue(t *testing.T, e *swarmDeployEnv, n int) {
	t.Helper()
	env := fmt.Sprintf("DB_PW=pw-%d\nGREETING=no-%d\n", n, n)
	if e.mgr.Has("sec") {
		if _, err := e.mgr.Update("sec", versionStack, env); err != nil {
			t.Fatal(err)
		}
	} else if _, err := e.mgr.Create("sec", versionStack, env); err != nil {
		t.Fatal(err)
	}
	if code, body := e.confirmedDeploy(t); code != http.StatusOK {
		t.Fatalf("deploy %d: %d %s", n, code, body)
	}
}

// wantUsedOnly fails unless the Swarm holds exactly want versions of the
// object and the service's current and previous spec name all of them.
func wantUsedOnly(t *testing.T, d *memManager, when, prefix string, want int) {
	t.Helper()
	have, used := d.names(prefix), d.used("sec_api", prefix)
	slices.Sort(have)
	slices.Sort(used)
	if len(have) != want || !slices.Equal(have, used) {
		t.Fatalf("%s: the Swarm has %v, the service uses %v; want %d and no other", when, have, used, want)
	}
}

// A stack whose secret and config change on every deploy keeps the current
// and the previous version of each, however often it is deployed.
func TestSwarmStackOldVersionsDoNotPileUp(t *testing.T) {
	e, d := newMemEnv(t)
	for n := 1; n <= 6; n++ {
		deployValue(t, e, n)
		d.settle(swarm.UpdateStateCompleted)
		waitHolds(t, e)
		for _, prefix := range []string{"sec_db_pw_", "sec_motd_"} {
			wantUsedOnly(t, d, fmt.Sprintf("after deploy %d", n), prefix, min(n, 2))
		}
	}
	// Deploying the same values again moves the previous spec on too.
	deployValue(t, e, 6)
	d.settle(swarm.UpdateStateCompleted)
	waitHolds(t, e)
	wantUsedOnly(t, d, "after an unchanged deploy", "sec_db_pw_", 1)
	secrets, configs := e.auditCount("cluster.secret_remove"), e.auditCount("cluster.config_remove")
	if secrets != 5 || configs != 5 || strings.Count(e.auditText(t), "unused version") != 10 {
		t.Fatalf("%d secret and %d config removals audited, want 5 each as unused versions", secrets, configs)
	}
}

// When the server stops following a rollout before it ends, the next
// deploy removes what that rollout left.
func TestSwarmStackOldVersionsAfterRestarts(t *testing.T) {
	e, d := newMemEnv(t)
	for n := 1; n <= 6; n++ {
		deployValue(t, e, n)
		dropHolds(t, e)
		d.settle(swarm.UpdateStateCompleted)
		if have := d.names("sec_db_pw_"); len(have) > 3 {
			t.Fatalf("after deploy %d without its cleanup: %v", n, have)
		}
	}
	deployValue(t, e, 7)
	d.settle(swarm.UpdateStateCompleted)
	waitHolds(t, e)
	wantUsedOnly(t, d, "after a followed deploy", "sec_db_pw_", 2)
	wantUsedOnly(t, d, "after a followed deploy", "sec_motd_", 2)
}

// Nothing is removed while an update is paused, since its tasks may still
// run older specs; the first rollout that completes cleans up after all of
// them. An automatic rollback leaves the version it returned to.
func TestSwarmStackOldVersionsAfterFailedRollouts(t *testing.T) {
	e, d := newMemEnv(t)
	for n := 1; n <= 4; n++ {
		deployValue(t, e, n)
		d.settle(swarm.UpdateStatePaused)
		waitHolds(t, e)
	}
	if have := d.names("sec_db_pw_"); len(have) != 4 {
		t.Fatalf("while the update is paused: %v, want all 4 kept", have)
	}
	deployValue(t, e, 5)
	d.settle(swarm.UpdateStateCompleted)
	waitHolds(t, e)
	wantUsedOnly(t, d, "after the rollout that completed", "sec_db_pw_", 2)

	before := d.used("sec_api", "sec_db_pw_")[0]
	deployValue(t, e, 6)
	d.settle(swarm.UpdateStateRollbackCompleted)
	waitHolds(t, e)
	if have := d.names("sec_db_pw_"); !slices.Equal(have, []string{before}) {
		t.Fatalf("after an automatic rollback: %v, want only %s", have, before)
	}
}

// A secret of the cluster page rotated again and again keeps its current
// and previous version, and only their values are stored.
func TestClusterSecretOldVersionsDoNotPileUp(t *testing.T) {
	e, d := newMemEnv(t)
	if code, body := e.createObj("secret", clusterObjectCreateRequest{Name: "tok", Value: testSecretValue}); code != http.StatusCreated {
		t.Fatalf("create %d: %s", code, body)
	}
	if _, err := e.mgr.Create("sec", uiSecretStack, ""); err != nil {
		t.Fatal(err)
	}
	if code, _, body := e.deploy("root", "sec", e.planHash(t, "sec")); code != http.StatusOK {
		t.Fatalf("deploy %d: %s", code, body)
	}
	waitHolds(t, e)
	values := func() (n int) {
		t.Helper()
		if err := e.db.QueryRow(`SELECT COUNT(*) FROM swarm_object_versions WHERE value_sealed <> ''`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for n := 2; n <= 6; n++ {
		_, p, body := e.rotatePreview(t, "root", false)
		if p.Hash == "" {
			t.Fatalf("preview %d: %s", n, body)
		}
		code, out, body := e.rotate(t, "root", rotateRequest{Value: fmt.Sprintf("value-%d", n), Confirm: p.Hash})
		if code != http.StatusOK || out.Rolling || out.Version != n {
			t.Fatalf("rotate to %d: %d %s", n, code, body)
		}
		d.settle(swarm.UpdateStateCompleted)
		waitHolds(t, e)
		wantUsedOnly(t, d, fmt.Sprintf("after rotating to %d", n), "tok_v", 2)
		if got := values(); got != 2 {
			t.Fatalf("after rotating to %d: %d values stored, want 2", n, got)
		}
	}
	// The deploy moves the previous spec to the current version; its
	// cleanup takes the version nothing names any more.
	if code, _, body := e.deploy("root", "sec", e.planHash(t, "sec")); code != http.StatusOK {
		t.Fatalf("deploy %d: %s", code, body)
	}
	d.settle(swarm.UpdateStateCompleted)
	waitHolds(t, e)
	wantUsedOnly(t, d, "after the next deploy", "tok_v", 1)
	if got := values(); got != 1 {
		t.Fatalf("after the next deploy: %d values stored, want 1", got)
	}
}
