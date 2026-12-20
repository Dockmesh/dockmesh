package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/rbac"
)

// netSwarm is fakeSwarm with the nodes and network writes of a manager.
type netSwarm struct {
	*fakeSwarm
	nmu      sync.Mutex
	nodes    []agents.SwarmNode
	creates  []agents.SwarmNetworkCreateReq
	removes  []agents.SwarmNetworkRemoveReq
	writeErr error
}

func (f *netSwarm) SwarmNodes(context.Context, string) ([]agents.SwarmNode, error) {
	f.nmu.Lock()
	defer f.nmu.Unlock()
	return append([]agents.SwarmNode(nil), f.nodes...), nil
}

func (f *netSwarm) SwarmNetworkCreate(_ context.Context, _ string, req agents.SwarmNetworkCreateReq) (agents.SwarmNetworkCreateResp, error) {
	f.nmu.Lock()
	defer f.nmu.Unlock()
	if f.writeErr != nil {
		return agents.SwarmNetworkCreateResp{}, f.writeErr
	}
	f.creates = append(f.creates, req)
	return agents.SwarmNetworkCreateResp{ID: strings.Repeat("c", 25), Name: req.Name}, nil
}

func (f *netSwarm) SwarmNetworkRemove(_ context.Context, _ string, req agents.SwarmNetworkRemoveReq) (agents.SwarmNetworkRemoveResp, error) {
	f.nmu.Lock()
	defer f.nmu.Unlock()
	if f.writeErr != nil {
		return agents.SwarmNetworkRemoveResp{}, f.writeErr
	}
	f.removes = append(f.removes, req)
	return agents.SwarmNetworkRemoveResp(req), nil
}

// memberHost is a node's host that lists containers.
type memberHost struct {
	host.Host
	id   string
	list []container.Summary
	err  error
}

func (m *memberHost) ID() string   { return m.id }
func (m *memberHost) Name() string { return m.id + "-name" }
func (m *memberHost) ListContainers(context.Context, bool) ([]container.Summary, error) {
	return m.list, m.err
}

func netID(c byte) string { return strings.Repeat(string(c), 25) }

func standalone(id, name, networkID string, labels map[string]string) container.Summary {
	return container.Summary{
		ID: id, Names: []string{"/" + name}, Labels: labels,
		NetworkSettings: &container.NetworkSettingsSummary{Networks: map[string]*network.EndpointSettings{"x": {NetworkID: networkID}}},
	}
}

func newNetEnv(t *testing.T) (*swarmDeployEnv, *netSwarm, *memberHost) {
	t.Helper()
	e := newSwarmDeployEnv(t)
	f := &netSwarm{fakeSwarm: e.fake, nodes: []agents.SwarmNode{
		{ID: "n1", Hostname: "m1", Role: "manager", Addr: "192.168.10.240", EngineVersion: "29.1.3"},
		{ID: "n2", Hostname: "w1", Role: "worker", Addr: "192.168.10.243", EngineVersion: "28.5.1"},
	}}
	e.fake.extraNets = []agents.SwarmNetwork{
		{ID: netID('a'), Name: "shared", Driver: "overlay", Subnets: []string{"10.20.0.0/24"}, Labels: map[string]string{agents.LabelDockmeshNetwork: "1"}},
		{ID: netID('i'), Name: "ingress", Driver: "overlay", Ingress: true, Subnets: []string{"10.0.0.0/24"}},
		{ID: netID('s'), Name: "ops_default", Driver: "overlay", Stack: "ops"},
	}
	mh := &memberHost{id: "local"}
	e.h.Hosts = host.NewFixedRegistry(mh, &memberHost{id: "a1"})
	e.h.SwarmOps = f
	e.router.Group(func(r chi.Router) {
		r.Use(middleware.NewAuth(e.h.Auth))
		r.Use(e.h.ClusterScope)
		r.With(middleware.RequirePerm(rbac.PermNetworksView)).Get("/api/v1/clusters/{id}/networks/{network}", e.h.ClusterNetwork)
		r.With(middleware.RequirePerm(rbac.PermNetworksCreate)).Post("/api/v1/clusters/{id}/networks", e.h.CreateClusterNetwork)
		r.With(middleware.RequirePerm(rbac.PermNetworksDelete)).Delete("/api/v1/clusters/{id}/networks/{network}", e.h.DeleteClusterNetwork)
	})
	return e, f, mh
}

func (e *swarmDeployEnv) createNet(user string, body clusterNetworkCreateRequest) (int, string) {
	rr := e.do(http.MethodPost, "/api/v1/clusters/c1/networks", e.login(user).AccessToken, body)
	return rr.Code, rr.Body.String()
}

func (e *swarmDeployEnv) netDetail(user, ref string) (int, clusterNetworkDetail, string) {
	rr := e.do(http.MethodGet, "/api/v1/clusters/c1/networks/"+ref, e.login(user).AccessToken, nil)
	var out clusterNetworkDetail
	_ = json.Unmarshal(rr.Body.Bytes(), &out)
	return rr.Code, out, rr.Body.String()
}

func (e *swarmDeployEnv) deleteNet(user, ref string) (int, string) {
	rr := e.do(http.MethodDelete, "/api/v1/clusters/c1/networks/"+ref, e.login(user).AccessToken, nil)
	return rr.Code, rr.Body.String()
}

func TestClusterNetworkCreate(t *testing.T) {
	e, f, _ := newNetEnv(t)
	root := e.user("root2", "admin")
	code, body := e.createNet("root2", clusterNetworkCreateRequest{Name: "web", Encrypted: true, Subnet: "10.30.0.0/24", Labels: map[string]string{"team": "a"}})
	if code != http.StatusCreated {
		t.Fatalf("create %d: %s", code, body)
	}
	if len(f.creates) != 1 {
		t.Fatalf("creates %+v", f.creates)
	}
	got := f.creates[0]
	if got.Name != "web" || !got.Encrypted || got.Attachable || got.Subnet != "10.30.0.0/24" || got.Labels["team"] != "a" || got.Labels[agents.LabelDockmeshNetwork] != root.ID {
		t.Fatalf("sent %+v", got)
	}
	if !strings.Contains(body, `"manager":"local"`) {
		t.Fatalf("answer %s", body)
	}
}

func TestClusterNetworkCreateRefusals(t *testing.T) {
	e, f, _ := newNetEnv(t)
	e.user("root2", "admin")
	ctx := context.Background()
	if err := e.h.Deployments.SetCluster(ctx, "shop", "c1", "deployed"); err != nil {
		t.Fatal(err)
	}
	f.extra = []agents.SwarmService{{ID: "s9", Name: "cli_web", Stack: "cli"}}
	for _, tc := range []struct {
		name string
		body clusterNetworkCreateRequest
		code int
		want string
	}{
		{"exists", clusterNetworkCreateRequest{Name: "shared"}, http.StatusConflict, "swarm_network_exists"},
		{"reserved", clusterNetworkCreateRequest{Name: "ingress"}, http.StatusBadRequest, "swarm_network_invalid"},
		{"dockmesh prefix", clusterNetworkCreateRequest{Name: "dockmesh_x"}, http.StatusBadRequest, "swarm_network_invalid"},
		{"marker from the caller", clusterNetworkCreateRequest{Name: "x", Labels: map[string]string{agents.LabelDockmeshNetwork: "7"}}, http.StatusBadRequest, "swarm_network_invalid"},
		{"stack label", clusterNetworkCreateRequest{Name: "x", Labels: map[string]string{agents.LabelStackNamespace: "shop"}}, http.StatusBadRequest, "swarm_network_invalid"},
		{"dockmesh stack prefix", clusterNetworkCreateRequest{Name: "shop_backend"}, http.StatusConflict, "swarm_network_stack_prefix"},
		{"cli stack prefix", clusterNetworkCreateRequest{Name: "cli_extra"}, http.StatusConflict, "swarm_network_stack_prefix"},
		{"namespace of a network", clusterNetworkCreateRequest{Name: "ops_more"}, http.StatusConflict, "swarm_network_stack_prefix"},
		{"subnet overlap", clusterNetworkCreateRequest{Name: "x", Subnet: "10.20.0.0/16"}, http.StatusConflict, "swarm_network_subnet_overlap"},
		{"ingress subnet", clusterNetworkCreateRequest{Name: "x", Subnet: "10.0.0.128/25"}, http.StatusConflict, "swarm_network_subnet_overlap"},
		{"node address", clusterNetworkCreateRequest{Name: "x", Subnet: "192.168.10.0/24"}, http.StatusConflict, "swarm_network_subnet_overlap"},
		{"bad gateway", clusterNetworkCreateRequest{Name: "x", Subnet: "10.40.0.0/24", Gateway: "10.41.0.1"}, http.StatusBadRequest, "swarm_network_invalid"},
	} {
		code, body := e.createNet("root2", tc.body)
		if code != tc.code || !strings.Contains(body, tc.want) {
			t.Errorf("%s: %d %s", tc.name, code, body)
		}
	}
	if len(f.creates) != 0 {
		t.Fatalf("refused creates were sent: %+v", f.creates)
	}
}

// Encrypted overlays leak on engines without the 2023 fix; one such node
// refuses the create, naming it.
func TestClusterNetworkEncryptedNeedsFixedEngines(t *testing.T) {
	e, f, _ := newNetEnv(t)
	e.user("root2", "admin")
	f.nodes = append(f.nodes, agents.SwarmNode{ID: "n3", Hostname: "old", Role: "worker", EngineVersion: "20.10.23"}, agents.SwarmNode{ID: "n4", Role: "worker"})
	code, body := e.createNet("root2", clusterNetworkCreateRequest{Name: "sec", Encrypted: true})
	if code != http.StatusConflict || !strings.Contains(body, "swarm_network_old_engine") || !strings.Contains(body, "old (20.10.23)") || !strings.Contains(body, "n4 (unknown version)") {
		t.Fatalf("old engine: %d %s", code, body)
	}
	if code, body := e.createNet("root2", clusterNetworkCreateRequest{Name: "plain"}); code != http.StatusCreated {
		t.Fatalf("unencrypted on old engines: %d %s", code, body)
	}
	if len(f.creates) != 1 || f.creates[0].Name != "plain" {
		t.Fatalf("creates %+v", f.creates)
	}
}

func TestClusterNetworkAgentTooOld(t *testing.T) {
	e, f, _ := newNetEnv(t)
	e.user("root2", "admin")
	f.writeErr = host.ErrAgentNoSwarmNetworksWrite
	code, body := e.createNet("root2", clusterNetworkCreateRequest{Name: "web"})
	if code != http.StatusServiceUnavailable || !strings.Contains(body, "agent_too_old") {
		t.Fatalf("old agent: %d %s", code, body)
	}
}

// Every delete guard refuses with the objects named, before the manager
// is asked; a free network is removed by id and name.
func TestClusterNetworkDeleteGuards(t *testing.T) {
	e, f, mh := newNetEnv(t)
	e.user("root2", "admin")
	ctx := context.Background()
	f.extraNets = append(f.extraNets,
		agents.SwarmNetwork{ID: netID('u'), Name: "used", Driver: "overlay"},
		agents.SwarmNetwork{ID: netID('e'), Name: "extnet", Driver: "overlay"},
		agents.SwarmNetwork{ID: netID('c'), Name: "attach", Driver: "overlay", Attachable: true},
		agents.SwarmNetwork{ID: netID('d'), Name: "shop_default", Driver: "overlay", Stack: "shop", Dockmesh: true},
	)
	f.extra = []agents.SwarmService{{ID: "s1", Name: "api", Networks: []string{netID('u')}}}
	if _, err := e.mgr.Create("shop", "services:\n  web:\n    image: nginx\n    networks: [extnet]\nnetworks:\n  extnet:\n    external: true\n", ""); err != nil {
		t.Fatal(err)
	}
	if err := e.h.Deployments.SetCluster(ctx, "shop", "c1", "deployed"); err != nil {
		t.Fatal(err)
	}
	mh.list = []container.Summary{
		standalone("ct1", "debug", netID('c'), nil),
		standalone("ct2", "task", netID('a'), map[string]string{labelSwarmTaskID: "t1"}),
	}
	for _, tc := range []struct {
		ref, refused, names string
	}{
		{"ingress", netRefuseIngress, "CLI task"},
		{"ops_default", netRefuseStack, "deployed outside Dockmesh"},
		{"shop_default", netRefuseStack, "compose file"},
		{"used", netRefuseServices, `"name":"api"`},
		{"extnet", netRefuseExternal, `"name":"shop","how":"external"`},
		{"attach", netRefuseContainers, `"name":"debug"`},
	} {
		code, body := e.deleteNet("root2", tc.ref)
		if code != http.StatusConflict || !strings.Contains(body, "swarm_network_in_use") || !strings.Contains(body, `"`+tc.refused+`"`) || !strings.Contains(body, tc.names) {
			t.Errorf("%s: %d %s", tc.ref, code, body)
		}
	}
	if len(f.removes) != 0 {
		t.Fatalf("guarded networks were sent: %+v", f.removes)
	}
	if code, body := e.deleteNet("root2", "nope"); code != http.StatusNotFound {
		t.Fatalf("unknown: %d %s", code, body)
	}
	if code, body := e.deleteNet("root2", "shared"); code != http.StatusNoContent {
		t.Fatalf("free network: %d %s", code, body)
	}
	if len(f.removes) != 1 || f.removes[0] != (agents.SwarmNetworkRemoveReq{ID: netID('a'), Name: "shared"}) {
		t.Fatalf("removes %+v", f.removes)
	}
}

// The detail names what holds the network only to callers who may see it;
// the rest is counted. External references and containers are read only
// for callers who may remove the network.
func TestClusterNetworkDetailRedacts(t *testing.T) {
	e, f, mh := newNetEnv(t)
	c1 := rbac.Scope{Type: rbac.ScopeCluster, Host: "c1"}
	e.role("net-view", []rbac.Perm{rbac.PermNetworksView}, c1)
	e.role("net-view-stacks", []rbac.Perm{rbac.PermNetworksView, rbac.PermStacksView}, c1)
	e.role("net-delete", []rbac.Perm{rbac.PermNetworksView, rbac.PermNetworksDelete}, c1)
	e.user("viewer", "net-view")
	e.user("stacks", "net-view-stacks")
	e.user("remover", "net-delete")
	e.user("root2", "admin")
	f.extra = []agents.SwarmService{{ID: "s1", Name: "secret_api", Networks: []string{netID('a')}}}
	f.extraNets = append(f.extraNets, agents.SwarmNetwork{ID: netID('o'), Name: "ops_web", Driver: "overlay", Stack: "ops", Labels: map[string]string{"ops.secret": "x"}})
	mh.list = []container.Summary{standalone("ct1", "debug", netID('a'), nil)}
	f.nodes = append(f.nodes, agents.SwarmNode{ID: "n3", Hostname: "bare", Role: "worker"})

	code, d, body := e.netDetail("viewer", "shared")
	if code != http.StatusOK {
		t.Fatalf("viewer %d: %s", code, body)
	}
	if d.InUse.HiddenServices != 1 || len(d.InUse.Services) != 0 || d.InUse.HiddenContainers != 0 || strings.Contains(body, "secret_api") || strings.Contains(body, "debug") {
		t.Fatalf("viewer sees %s", body)
	}
	if !d.CreatedHere || len(d.Network.Labels) != 0 || d.Network.ID != netID('a') || !d.InUse.Partial || len(d.DeleteRefused) != 1 {
		t.Fatalf("viewer detail %+v", d)
	}
	if _, d, body = e.netDetail("viewer", "ops_web"); len(d.Network.Labels) != 0 || strings.Contains(body, "ops.secret") {
		t.Fatalf("stack labels without stacks.view: %s", body)
	}
	if _, d, _ = e.netDetail("stacks", "ops_web"); d.Network.Labels["ops.secret"] != "x" {
		t.Fatalf("stack labels with stacks.view: %+v", d.Network)
	}
	_, d, _ = e.netDetail("stacks", netID('a'))
	if len(d.InUse.Services) != 1 || d.InUse.Services[0].Name != "secret_api" || !d.InUse.Partial {
		t.Fatalf("stacks.view detail %+v", d.InUse)
	}
	_, d, body = e.netDetail("remover", "shared")
	if d.InUse.Partial || d.InUse.HiddenContainers != 1 || len(d.InUse.Containers) != 0 || strings.Contains(body, "debug") || !slices.Equal(d.DeleteRefused, []string{"services", "containers"}) {
		t.Fatalf("remover detail %s", body)
	}
	_, d, _ = e.netDetail("root2", "shared")
	if len(d.InUse.Containers) != 1 || d.InUse.Containers[0].HostName != "local-name" || d.InUse.NodesWithoutAgent != 1 {
		t.Fatalf("admin detail %+v", d.InUse)
	}
	mh.err = host.ErrAgentOffline
	_, d, _ = e.netDetail("root2", "shared")
	if len(d.InUse.UncheckedHosts) != 1 || d.InUse.UncheckedHosts[0] != "local" {
		t.Fatalf("offline member %+v", d.InUse)
	}
}

// A Dockmesh stack on the cluster whose compose file can't be read may
// name the network as external; the delete is refused until it is fixed.
func TestClusterNetworkDeleteRefusedWithUnreadableStack(t *testing.T) {
	e, f, _ := newNetEnv(t)
	e.user("root2", "admin")
	if _, err := e.mgr.Create("broken", "services:\n  web:\n    image: nginx\n    networks: [shared]\nnetworks:\n  shared:\n    external: true\n", ""); err != nil {
		t.Fatal(err)
	}
	if err := e.h.Deployments.SetCluster(context.Background(), "broken", "c1", "deployed"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.mgr.Root(), "broken", "compose.yaml"), []byte("services: [\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, body := e.deleteNet("root2", "shared")
	if code != http.StatusConflict || !strings.Contains(body, `"unreadable"`) || !strings.Contains(body, `"unreadable_stacks":["broken"]`) {
		t.Fatalf("delete with an unreadable stack: %d %s", code, body)
	}
	if !strings.Contains(body, "compose file of stack broken can't be read") || !strings.Contains(body, "fix its compose file") {
		t.Fatalf("refusal names neither the stack nor the fix: %s", body)
	}
	if len(f.removes) != 0 {
		t.Fatalf("removes %+v", f.removes)
	}
}

func TestUnreadableRefusedText(t *testing.T) {
	for _, tc := range []struct {
		name    string
		stacks  []string
		hidden  int
		want    []string
		notWant []string
	}{
		{"visible", []string{"broken"}, 0, []string{"stack broken", "may need shared", "fix its compose file", "delete the stack"}, []string{"can't view"}},
		{"several", []string{"a", "b"}, 0, []string{"stack a, b"}, []string{"can't view"}},
		{"mixed", []string{"a"}, 2, []string{"stack a", "2 stack(s) you can't view", "fix its compose file"}, nil},
		{"hidden only", nil, 3, []string{"3 stack(s)", "can't view", "someone who can view them"}, []string{"stack ,"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := unreadableRefusedText("shared", tc.stacks, tc.hidden)
			for _, w := range tc.want {
				if !strings.Contains(got, w) {
					t.Errorf("%q lacks %q", got, w)
				}
			}
			for _, w := range tc.notWant {
				if strings.Contains(got, w) {
					t.Errorf("%q has %q", got, w)
				}
			}
		})
	}
}

// Cluster roles reach the network routes; a host role on the manager's
// own host does not, since an overlay spans every node.
func TestClusterNetworkAccess(t *testing.T) {
	e, f, _ := newNetEnv(t)
	c1 := rbac.Scope{Type: rbac.ScopeCluster, Host: "c1"}
	all := []rbac.Perm{rbac.PermNetworksView, rbac.PermNetworksCreate, rbac.PermNetworksDelete}
	e.role("net-view", []rbac.Perm{rbac.PermNetworksView}, c1)
	e.role("net-admin", all, c1)
	e.role("local-net-admin", all, rbac.Scope{Type: rbac.ScopeHost, Host: "local"})
	for _, r := range []string{"net-view", "net-admin", "local-net-admin"} {
		e.user("u-"+r, r)
	}
	for _, tc := range []struct {
		user                 string
		view, create, remove int
	}{
		{"u-net-view", http.StatusOK, http.StatusForbidden, http.StatusForbidden},
		{"u-net-admin", http.StatusOK, http.StatusCreated, http.StatusNoContent},
		{"u-local-net-admin", http.StatusForbidden, http.StatusForbidden, http.StatusForbidden},
	} {
		if code, _, body := e.netDetail(tc.user, "shared"); code != tc.view {
			t.Errorf("%s view: %d, want %d: %s", tc.user, code, tc.view, body)
		}
		if code, body := e.createNet(tc.user, clusterNetworkCreateRequest{Name: "n-" + tc.user}); code != tc.create {
			t.Errorf("%s create: %d, want %d: %s", tc.user, code, tc.create, body)
		}
		if code, body := e.deleteNet(tc.user, "shared"); code != tc.remove {
			t.Errorf("%s delete: %d, want %d: %s", tc.user, code, tc.remove, body)
		}
	}
	if len(f.creates) != 1 || len(f.removes) != 1 {
		t.Fatalf("writes %d creates, %d removes", len(f.creates), len(f.removes))
	}
}
