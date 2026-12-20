package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/clusters"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/stacklock"
	"github.com/dockmesh/dockmesh/internal/swarmplace"
)

// nodeSwarm is fakeSwarm with a placement view the node frames act on.
type nodeSwarm struct {
	*fakeSwarm
	nmu       sync.Mutex
	place     agents.SwarmPlacementResp
	placeErr  error
	updateErr error
	updates   []agents.SwarmNodeUpdateReq
}

func (f *nodeSwarm) SwarmPlacement(context.Context, string) (agents.SwarmPlacementResp, error) {
	f.nmu.Lock()
	defer f.nmu.Unlock()
	if f.placeErr != nil {
		return agents.SwarmPlacementResp{}, f.placeErr
	}
	out := f.place
	out.Nodes = append([]agents.SwarmNode(nil), f.place.Nodes...)
	return out, nil
}

func (f *nodeSwarm) SwarmNodeUpdate(_ context.Context, _ string, req agents.SwarmNodeUpdateReq) (agents.SwarmNodeUpdateResp, error) {
	f.nmu.Lock()
	defer f.nmu.Unlock()
	if f.updateErr != nil {
		return agents.SwarmNodeUpdateResp{}, f.updateErr
	}
	f.updates = append(f.updates, req)
	for i := range f.place.Nodes {
		if f.place.Nodes[i].ID == req.NodeID {
			f.place.Nodes[i].Availability = req.Availability
		}
	}
	return agents.SwarmNodeUpdateResp{NodeID: req.NodeID, Hostname: "w1"}, nil
}

func (f *nodeSwarm) setAvailability(node, a string) {
	f.nmu.Lock()
	defer f.nmu.Unlock()
	for i := range f.place.Nodes {
		if f.place.Nodes[i].ID == node {
			f.place.Nodes[i].Availability = a
		}
	}
}

func newNodeEnv(t *testing.T) (*swarmDeployEnv, *nodeSwarm) {
	t.Helper()
	e := newSwarmDeployEnv(t)
	one := uint64(1)
	f := &nodeSwarm{fakeSwarm: e.fake, place: agents.SwarmPlacementResp{
		Nodes: []agents.SwarmNode{
			{ID: "n1", Hostname: "m1", Role: "manager", State: "ready", Availability: "active", Leader: true, NanoCPUs: 2e9, MemoryBytes: 4 << 30},
			{ID: "n2", Hostname: "w1", Role: "worker", State: "ready", Availability: "active", NanoCPUs: 2e9, MemoryBytes: 4 << 30},
		},
		Services: []agents.SwarmPlacementService{
			{ID: "s1", Name: "app_pinned", Stack: "app", Mode: "replicated", Replicas: &one,
				Constraints: []string{"node.hostname == w1"}, LocalMounts: []agents.SwarmLocalMount{{Type: "volume", Source: "app_data", Target: "/data"}}},
		},
		Tasks: []agents.SwarmPlacementTask{{ID: "t1", ServiceID: "s1", NodeID: "n2", State: "running"}},
	}}
	e.h.SwarmOps = f
	e.h.Clusters.SetNotices(e.h.Notices)
	e.router.Group(func(r chi.Router) {
		r.Use(middleware.NewAuth(e.h.Auth))
		r.Use(e.h.ClusterScope)
		r.With(middleware.RequirePerm(rbac.PermHostsView)).Post("/api/v1/clusters/{id}/nodes/{node}/availability/preview", e.h.ClusterNodeAvailabilityPreview)
		r.With(middleware.RequirePerm(rbac.PermHostsUpdate)).Post("/api/v1/clusters/{id}/nodes/{node}/availability", e.h.SetClusterNodeAvailability)
	})
	return e, f
}

func (e *swarmDeployEnv) nodePreview(user, node, to string) (int, nodeAvailabilityPreview, string) {
	rr := e.do(http.MethodPost, "/api/v1/clusters/c1/nodes/"+node+"/availability/preview", e.login(user).AccessToken, nodeAvailabilityRequest{Availability: to})
	var out nodeAvailabilityPreview
	_ = json.Unmarshal(rr.Body.Bytes(), &out)
	return rr.Code, out, rr.Body.String()
}

func (e *swarmDeployEnv) setNode(user, node, to, confirm string) (int, string) {
	rr := e.do(http.MethodPost, "/api/v1/clusters/c1/nodes/"+node+"/availability", e.login(user).AccessToken, nodeAvailabilityRequest{Availability: to, Confirm: confirm})
	return rr.Code, rr.Body.String()
}

func (e *swarmDeployEnv) noticeOpen(t *testing.T, key string) bool {
	t.Helper()
	keys, err := e.h.Notices.OpenKeys(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	return len(keys) == 1 && keys[0] == key
}

func TestNodeDrainNeedsTheConfirmedPreview(t *testing.T) {
	e, f := newNodeEnv(t)
	e.user("root2", "admin")
	code, p, body := e.nodePreview("root2", "n2", "drain")
	if code != http.StatusOK {
		t.Fatalf("preview %d: %s", code, body)
	}
	if p.Hash == "" || p.Manager != "local" || p.From != "active" || len(p.Services) != 1 || p.Services[0].Outcome != swarmplace.OutcomeNoNode || len(p.Data) != 1 {
		t.Fatalf("preview %s", body)
	}

	if code, body := e.setNode("root2", "n2", "drain", ""); code != http.StatusConflict || !strings.Contains(body, "swarm_node_preview_changed") {
		t.Fatalf("drain without confirm: %d %s", code, body)
	}
	if code, body := e.setNode("root2", "n2", "drain", strings.Repeat("0", 64)); code != http.StatusConflict || !strings.Contains(body, "swarm_node_preview_changed") {
		t.Fatalf("drain with a stale hash: %d %s", code, body)
	}
	if len(f.updates) != 0 {
		t.Fatalf("unconfirmed drain sent %+v", f.updates)
	}
	if code, body := e.setNode("root2", "n2", "drain", p.Hash); code != http.StatusOK {
		t.Fatalf("confirmed drain %d: %s", code, body)
	}
	if len(f.updates) != 1 || f.updates[0] != (agents.SwarmNodeUpdateReq{NodeID: "n2", From: "active", Availability: "drain"}) {
		t.Fatalf("updates %+v", f.updates)
	}
	if !e.noticeOpen(t, "swarm.node-drained.c1.n2") {
		t.Fatal("no notice for the drained node")
	}

	// Active again needs no preview, and ends the notice.
	if code, body := e.setNode("root2", "n2", "active", ""); code != http.StatusOK {
		t.Fatalf("activate %d: %s", code, body)
	}
	if e.noticeOpen(t, "swarm.node-drained.c1.n2") {
		t.Fatal("notice still open after the node is active")
	}
	if code, body := e.setNode("root2", "n2", "active", ""); code != http.StatusConflict || !strings.Contains(body, `"refused":"unchanged"`) {
		t.Fatalf("same availability: %d %s", code, body)
	}
}

// A changed outcome between preview and confirm makes the confirmed hash
// stale: the user has to look again.
func TestNodeDrainRefusesAChangedPreview(t *testing.T) {
	e, f := newNodeEnv(t)
	e.user("root2", "admin")
	_, p, _ := e.nodePreview("root2", "n2", "drain")
	f.nmu.Lock()
	f.place.Services[0].Constraints = nil
	f.nmu.Unlock()
	code, body := e.setNode("root2", "n2", "drain", p.Hash)
	if code != http.StatusConflict || !strings.Contains(body, "swarm_node_preview_changed") || !strings.Contains(body, `"outcome":"moves"`) {
		t.Fatalf("changed preview: %d %s", code, body)
	}
	if len(f.updates) != 0 {
		t.Fatalf("sent %+v", f.updates)
	}
}

func TestNodeAvailabilityRefusesTheLastActiveNode(t *testing.T) {
	e, f := newNodeEnv(t)
	e.user("root2", "admin")
	f.setAvailability("n1", "drain")
	for _, to := range []string{"pause", "drain"} {
		code, p, body := e.nodePreview("root2", "n2", to)
		if code != http.StatusOK || p.Refused != swarmplace.RefuseLastActive {
			t.Fatalf("preview %s: %d %s", to, code, body)
		}
		code, body = e.setNode("root2", "n2", to, p.Hash)
		if code != http.StatusConflict || !strings.Contains(body, `"refused":"last_active"`) {
			t.Fatalf("%s the last active node: %d %s", to, code, body)
		}
	}
	if len(f.updates) != 0 {
		t.Fatalf("sent %+v", f.updates)
	}
	if code, body := e.setNode("root2", "n1", "active", ""); code != http.StatusOK {
		t.Fatalf("activate n1: %d %s", code, body)
	}
	if code, body := e.setNode("root2", "n2", "pause", ""); code != http.StatusOK {
		t.Fatalf("pause with another active node: %d %s", code, body)
	}
	if !e.noticeOpen(t, "swarm.node-drained.c1.n2") {
		t.Fatal("no notice for the paused node")
	}
}

// Cluster roles reach the node routes; a host role on the manager's own
// host does not. Without stacks.view the preview names no service.
func TestNodeAvailabilityAccess(t *testing.T) {
	e, _ := newNodeEnv(t)
	c1 := rbac.Scope{Type: rbac.ScopeCluster, Host: "c1"}
	e.role("nodes-view", []rbac.Perm{rbac.PermHostsView}, c1)
	e.role("nodes-view-stacks", []rbac.Perm{rbac.PermHostsView, rbac.PermStacksView}, c1)
	e.role("nodes-admin", []rbac.Perm{rbac.PermHostsView, rbac.PermHostsUpdate}, c1)
	e.role("local-admin", []rbac.Perm{rbac.PermHostsView, rbac.PermHostsUpdate, rbac.PermStacksView}, rbac.Scope{Type: rbac.ScopeHost, Host: "local"})
	for _, r := range []string{"nodes-view", "nodes-view-stacks", "nodes-admin", "local-admin"} {
		e.user("u-"+r, r)
	}
	for _, tc := range []struct {
		user           string
		preview, pause int
	}{
		{"u-nodes-view", http.StatusOK, http.StatusForbidden},
		{"u-nodes-view-stacks", http.StatusOK, http.StatusForbidden},
		{"u-nodes-admin", http.StatusOK, http.StatusOK},
		{"u-local-admin", http.StatusForbidden, http.StatusForbidden},
	} {
		if code, _, body := e.nodePreview(tc.user, "n2", "drain"); code != tc.preview {
			t.Errorf("%s preview: %d, want %d: %s", tc.user, code, tc.preview, body)
		}
		if code, body := e.setNode(tc.user, "n2", "pause", ""); code != tc.pause {
			t.Errorf("%s pause: %d, want %d: %s", tc.user, code, tc.pause, body)
		}
		if tc.pause == http.StatusOK {
			if code, body := e.setNode(tc.user, "n2", "active", ""); code != http.StatusOK {
				t.Errorf("%s active: %d %s", tc.user, code, body)
			}
		}
	}
	_, p, body := e.nodePreview("u-nodes-view", "n2", "drain")
	if len(p.Services) != 0 || len(p.Data) != 0 || p.HiddenServices != 1 || strings.Contains(body, "app_pinned") || strings.Contains(body, "app_data") {
		t.Errorf("preview without stacks.view: %s", body)
	}
	_, p, _ = e.nodePreview("u-nodes-view-stacks", "n2", "drain")
	if len(p.Services) != 1 || p.HiddenServices != 0 {
		t.Errorf("preview with stacks.view: %+v", p)
	}
}

func TestNodeAvailabilityErrors(t *testing.T) {
	e, f := newNodeEnv(t)
	e.user("root2", "admin")
	if code, _, body := e.nodePreview("root2", "nope", "drain"); code != http.StatusNotFound {
		t.Errorf("unknown node: %d %s", code, body)
	}
	if code, _, body := e.nodePreview("root2", "N2!", "drain"); code != http.StatusBadRequest {
		t.Errorf("bad node id: %d %s", code, body)
	}
	if code, _, body := e.nodePreview("root2", "n2", "maintenance"); code != http.StatusBadRequest {
		t.Errorf("bad availability: %d %s", code, body)
	}
	f.placeErr = host.ErrAgentNoSwarmNodesWrite
	if code, _, body := e.nodePreview("root2", "n2", "drain"); code != http.StatusServiceUnavailable || !strings.Contains(body, "agent_too_old") {
		t.Errorf("old agent: %d %s", code, body)
	}
	f.placeErr = nil
	f.updateErr = errors.Join(agents.ErrSwarmWriteRefused, errors.New("node w1 is drain by now, not active; preview again"))
	if code, body := e.setNode("root2", "n2", "pause", ""); code != http.StatusConflict || !strings.Contains(body, "swarm_write_refused") {
		t.Errorf("manager refused: %d %s", code, body)
	}
}

// quorumHosts answers the node list like a manager whose Swarm lost its
// leader.
type quorumHosts struct{ swarmHosts }

func (quorumHosts) SwarmNodeList(context.Context, string) (agents.SwarmNodesResp, error) {
	return agents.SwarmNodesResp{}, errors.New("rpc error: code = Unknown desc = The swarm does not have a leader")
}

func TestNodeAvailabilityRefusedWithoutQuorum(t *testing.T) {
	e, f := newNodeEnv(t)
	e.user("root2", "admin")
	lost := clusters.New(e.db, quorumHosts{})
	if err := lost.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.h.Clusters = lost
	c, err := lost.Get(context.Background(), "c1")
	if err != nil || c.Status == nil || c.Status.State != clusters.StateNoQuorum {
		t.Fatalf("cluster state %+v %v", c.Status, err)
	}
	if code, _, body := e.nodePreview("root2", "n2", "drain"); code != http.StatusConflict || !strings.Contains(body, `"refused":"no_quorum"`) {
		t.Errorf("preview: %d %s", code, body)
	}
	if code, body := e.setNode("root2", "n2", "active", ""); code != http.StatusConflict || !strings.Contains(body, `"refused":"no_quorum"`) {
		t.Errorf("set: %d %s", code, body)
	}
	if len(f.updates) != 0 {
		t.Fatalf("sent %+v", f.updates)
	}
}

// Changes of different nodes in one cluster are serialised: the rule that
// keeps one node active spans the cluster.
func TestNodeAvailabilityTakesTheClusterLock(t *testing.T) {
	e, f := newNodeEnv(t)
	e.user("root2", "admin")
	release, err := e.h.StackLocks.TryLock(stacklock.ClusterKey("c1", "nodes"), stacklock.OpNodeAvailability)
	if err != nil {
		t.Fatal(err)
	}
	code, body := e.setNode("root2", "n1", "pause", "")
	release()
	if code != http.StatusConflict || !strings.Contains(body, "stack_busy") {
		t.Fatalf("while another node changes: %d %s", code, body)
	}
	if len(f.updates) != 0 {
		t.Fatalf("sent %+v", f.updates)
	}
	if code, body := e.setNode("root2", "n1", "pause", ""); code != http.StatusOK {
		t.Fatalf("after release: %d %s", code, body)
	}
}
