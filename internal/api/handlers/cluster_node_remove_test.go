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
	"github.com/dockmesh/dockmesh/internal/clusters"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/operations"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/stacklock"
)

// removeHosts is joinHosts in which nodes can be drained, leave and be
// removed: a1 is worker n2 with an agent; n4 is a worker without one.
type removeHosts struct {
	*joinHosts
	rmu       sync.Mutex
	services  []agents.SwarmPlacementService
	tasks     []agents.SwarmPlacementTask
	old       map[string]bool
	offline   map[string]bool
	tasksStay bool
	staysUp   bool
	leaveErr  error
	updates   []agents.SwarmNodeUpdateReq
	leaves    []agents.SwarmLeaveReq
	removes   []agents.SwarmNodeRemoveReq
	rotations int
	rotateErr error
}

func (f *removeHosts) node(id string) *agents.SwarmNode {
	for i := range f.nodes {
		if f.nodes[i].ID == id {
			return &f.nodes[i]
		}
	}
	return nil
}

func (f *removeHosts) SwarmPlacement(_ context.Context, id string) (agents.SwarmPlacementResp, error) {
	if id != "local" {
		return agents.SwarmPlacementResp{}, agents.ErrNotSwarmManager
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rmu.Lock()
	defer f.rmu.Unlock()
	return agents.SwarmPlacementResp{
		Nodes: slices.Clone(f.nodes), Services: slices.Clone(f.services), Tasks: slices.Clone(f.tasks),
	}, nil
}

func (f *removeHosts) SwarmNodeUpdate(_ context.Context, _ string, req agents.SwarmNodeUpdateReq) (agents.SwarmNodeUpdateResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rmu.Lock()
	defer f.rmu.Unlock()
	f.updates = append(f.updates, req)
	f.node(req.NodeID).Availability = req.Availability
	if req.Availability == agents.NodeDrain && !f.tasksStay {
		f.tasks = slices.DeleteFunc(f.tasks, func(t agents.SwarmPlacementTask) bool { return t.NodeID == req.NodeID })
	}
	return agents.SwarmNodeUpdateResp{NodeID: req.NodeID}, nil
}

func (f *removeHosts) SwarmRemoveSupport(id string) error {
	f.rmu.Lock()
	defer f.rmu.Unlock()
	switch {
	case f.offline[id]:
		return host.ErrAgentOffline
	case f.old[id]:
		return host.ErrAgentNoSwarmNodeRemove
	}
	return nil
}

func (f *removeHosts) SwarmLeave(_ context.Context, id string, req agents.SwarmLeaveReq) (agents.SwarmLeaveResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rmu.Lock()
	defer f.rmu.Unlock()
	f.leaves = append(f.leaves, req)
	if f.leaveErr != nil {
		return agents.SwarmLeaveResp{}, f.leaveErr
	}
	f.info[id].Swarm = &agents.SwarmState{NodeState: "inactive"}
	if !f.staysUp {
		f.node(req.NodeID).State = "down"
	}
	return agents.SwarmLeaveResp{NodeState: "inactive"}, nil
}

func (f *removeHosts) SwarmNodeRemove(_ context.Context, _ string, req agents.SwarmNodeRemoveReq) (agents.SwarmNodeRemoveResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rmu.Lock()
	defer f.rmu.Unlock()
	f.removes = append(f.removes, req)
	f.nodes = slices.DeleteFunc(f.nodes, func(n agents.SwarmNode) bool { return n.ID == req.NodeID })
	return agents.SwarmNodeRemoveResp{NodeID: req.NodeID}, nil
}

func (f *removeHosts) SwarmJoinRotate(context.Context, string) (agents.SwarmJoinRotateResp, error) {
	f.rmu.Lock()
	defer f.rmu.Unlock()
	f.rotations++
	if f.rotateErr != nil {
		return agents.SwarmJoinRotateResp{}, f.rotateErr
	}
	return agents.SwarmJoinRotateResp{Rotated: true}, nil
}

func (f *removeHosts) sent() (updates, leaves, removes int) {
	f.rmu.Lock()
	defer f.rmu.Unlock()
	return len(f.updates), len(f.leaves), len(f.removes)
}

func newRemoveEnv(t *testing.T) (*swarmDeployEnv, *removeHosts) {
	t.Helper()
	e, j := newJoinEnv(t)
	one := uint64(1)
	f := &removeHosts{
		joinHosts: j,
		services: []agents.SwarmPlacementService{{ID: "s1", Name: "app_pinned", Stack: "app", Mode: "replicated", Replicas: &one,
			Constraints: []string{"node.hostname == w1"}, LocalMounts: []agents.SwarmLocalMount{{Type: "volume", Source: "app_data", Target: "/data"}}}},
		tasks:   []agents.SwarmPlacementTask{{ID: "t1", ServiceID: "s1", NodeID: "n2", State: "running"}},
		old:     map[string]bool{},
		offline: map[string]bool{},
	}
	for i := range j.nodes {
		j.nodes[i].Availability = agents.NodeActive
	}
	j.nodes = append(j.nodes, agents.SwarmNode{ID: "n4", Hostname: "w2", Role: "worker", State: "ready", Availability: agents.NodeActive})
	e.h.SwarmOps = f
	e.h.Clusters = clusters.New(e.db, f)
	e.h.Clusters.SetNotices(e.h.Notices)
	e.h.Operations = operations.New(e.db)
	e.h.nodeRemovePoll = time.Millisecond
	if err := e.h.Clusters.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.router.Group(func(r chi.Router) {
		r.Use(middleware.NewAuth(e.h.Auth))
		r.Use(e.h.ClusterScope)
		r.With(middleware.RequirePerm(rbac.PermHostsView)).Post("/api/v1/clusters/{id}/nodes/{node}/remove/preview", e.h.ClusterNodeRemovePreview)
		r.With(middleware.RequirePerm(rbac.PermClustersNodes)).Post("/api/v1/clusters/{id}/nodes/{node}/remove", e.h.RemoveClusterNode)
		r.With(middleware.RequirePerm(rbac.PermClustersNodes)).Post("/api/v1/clusters/{id}/nodes/join/tokens/rotate", e.h.RotateClusterJoinTokens)
	})
	return e, f
}

func (e *swarmDeployEnv) removePreview(user, node string) (int, nodeRemovePreview, string) {
	rr := e.do(http.MethodPost, "/api/v1/clusters/c1/nodes/"+node+"/remove/preview", e.login(user).AccessToken, nil)
	var out nodeRemovePreview
	_ = json.Unmarshal(rr.Body.Bytes(), &out)
	return rr.Code, out, rr.Body.String()
}

func (e *swarmDeployEnv) removeNode(user, node, confirm string) (int, nodeRemoveStarted, string) {
	rr := e.do(http.MethodPost, "/api/v1/clusters/c1/nodes/"+node+"/remove", e.login(user).AccessToken, nodeRemoveRequest{Confirm: confirm})
	var out nodeRemoveStarted
	_ = json.Unmarshal(rr.Body.Bytes(), &out)
	return rr.Code, out, rr.Body.String()
}

// waitOp waits for the remove operation id to end and returns it.
func (e *swarmDeployEnv) waitOp(t *testing.T, id string) *operations.Operation {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		op, err := e.h.Operations.Get(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if !op.Status.Active() {
			// The audit entry follows the end of the operation.
			for time.Now().Before(deadline) && e.auditCount("cluster.node_remove") == 0 {
				time.Sleep(time.Millisecond)
			}
			return op
		}
		if time.Now().After(deadline) {
			t.Fatalf("operation still %s: %+v", op.Status, op.Steps)
		}
		time.Sleep(time.Millisecond)
	}
}

func (e *swarmDeployEnv) auditCount(action string) int {
	n := 0
	_ = e.db.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE action = ?`, action).Scan(&n)
	return n
}

func stepStatus(op *operations.Operation) map[string]operations.StepStatus {
	out := map[string]operations.StepStatus{}
	for _, s := range op.Steps {
		out[s.Key] = s.Status
	}
	return out
}

func TestNodeRemovePreview(t *testing.T) {
	cases := []struct {
		name    string
		node    string
		setup   func(*removeHosts)
		mode    string
		refused string
		drain   bool
	}{
		{name: "worker with an agent leaves after a drain", node: "n2", mode: removeModeLeave, drain: true},
		{name: "drained worker needs no drain", node: "n2", setup: func(f *removeHosts) { f.node("n2").Availability = agents.NodeDrain }, mode: removeModeLeave},
		{name: "manager is refused", node: "n1", refused: removeRefuseManager},
		{name: "running worker without agent is refused", node: "n4", refused: removeRefuseRunning},
		{name: "down worker without agent is only removed", node: "n4", setup: func(f *removeHosts) { f.node("n4").State = "down" }, mode: removeModeDown},
		{name: "offline agent on a running worker is refused", node: "n2", setup: func(f *removeHosts) { f.offline["a1"] = true }, refused: removeRefuseRunning},
		{name: "old agent is refused", node: "n2", setup: func(f *removeHosts) { f.old["a1"] = true }, refused: removeRefuseAgentOld},
		{name: "down worker with an old agent is only removed", node: "n2", setup: func(f *removeHosts) { f.old["a1"] = true; f.node("n2").State = "down" }, mode: removeModeDown},
		{name: "last active node is refused", node: "n2", setup: func(f *removeHosts) {
			f.node("n1").Availability = agents.NodeDrain
			f.node("n4").Availability = agents.NodePause
		}, refused: "last_active", drain: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, f := newRemoveEnv(t)
			if tc.setup != nil {
				tc.setup(f)
			}
			code, p, body := e.removePreview("root2", tc.node)
			if code != http.StatusOK || p.Mode != tc.mode || p.Refused != tc.refused || (p.Drain != nil) != tc.drain || p.Hash == "" {
				t.Fatalf("%d mode %q refused %q drain %v: %s", code, p.Mode, p.Refused, p.Drain != nil, body)
			}
			if tc.drain && tc.refused == "" && (len(p.Drain.Services) != 1 || len(p.Drain.Data) != 1) {
				t.Fatalf("drain preview %+v", p.Drain)
			}
			if u, l, r := f.sent(); u+l+r != 0 {
				t.Fatal("a preview changed the Swarm")
			}
		})
	}
}

func TestNodeRemoveDrainsLeavesAndRemoves(t *testing.T) {
	e, f := newRemoveEnv(t)
	_, p, _ := e.removePreview("root2", "n2")
	code, started, body := e.removeNode("root2", "n2", p.Hash)
	if code != http.StatusAccepted || started.OperationID == "" || started.Mode != removeModeLeave {
		t.Fatalf("%d: %s", code, body)
	}
	op := e.waitOp(t, started.OperationID)
	if op.Status != operations.StatusSucceeded || op.Kind != operations.KindClusterNodeRemove {
		t.Fatalf("operation %s %q: %+v", op.Status, op.Error, op.Steps)
	}
	for _, s := range []string{stepRemoveDrain, stepRemoveTasks, stepRemoveLeave, stepRemoveDown, stepRemoveNode} {
		if stepStatus(op)[s] != operations.StepSucceeded {
			t.Fatalf("step %s %s", s, stepStatus(op)[s])
		}
	}
	if f.updates[0] != (agents.SwarmNodeUpdateReq{NodeID: "n2", From: agents.NodeActive, Availability: agents.NodeDrain}) {
		t.Fatalf("drain %+v", f.updates)
	}
	if len(f.leaves) != 1 || f.leaves[0].NodeID != "n2" || len(f.removes) != 1 || f.removes[0].NodeID != "n2" {
		t.Fatalf("leaves %+v removes %+v", f.leaves, f.removes)
	}
	c, err := e.h.Clusters.Get(context.Background(), "c1")
	if err != nil {
		t.Fatal(err)
	}
	if clusters.HostOfNode(c)["n2"] != "" {
		t.Fatalf("a1 is still a member: %+v", c.Members)
	}
	var details string
	if err := e.db.QueryRow(`SELECT details FROM audit_log WHERE action = 'cluster.node_remove'`).Scan(&details); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(details, `"forced":false`) || !strings.Contains(details, `"steps":["drain","tasks","leave","down","remove"]`) || strings.Contains(details, `"error"`) {
		t.Fatalf("audit %s", details)
	}
	if e.noticeOpen(t, "swarm.node-drained.c1.n2") {
		t.Fatal("the drained notice outlived the node")
	}
}

func TestNodeRemoveOfADownNodeOnlyRemoves(t *testing.T) {
	e, f := newRemoveEnv(t)
	f.node("n4").State = "down"
	_, p, _ := e.removePreview("root2", "n4")
	code, started, body := e.removeNode("root2", "n4", p.Hash)
	if code != http.StatusAccepted {
		t.Fatalf("%d: %s", code, body)
	}
	op := e.waitOp(t, started.OperationID)
	if op.Status != operations.StatusSucceeded || stepStatus(op)[stepRemoveLeave] != operations.StepSkipped || stepStatus(op)[stepRemoveNode] != operations.StepSucceeded {
		t.Fatalf("operation %s: %+v", op.Status, op.Steps)
	}
	if u, l, r := f.sent(); u != 0 || l != 0 || r != 1 {
		t.Fatalf("updates %d leaves %d removes %d", u, l, r)
	}
}

func TestNodeRemoveRefusals(t *testing.T) {
	cases := []struct {
		name    string
		node    string
		setup   func(*removeHosts)
		confirm func(p nodeRemovePreview) string
		code    string
	}{
		{name: "manager", node: "n1", code: "swarm_node_refused"},
		{name: "running worker without agent", node: "n4", code: "swarm_node_refused"},
		{name: "stale preview", node: "n2", confirm: func(nodeRemovePreview) string { return "0000" }, code: "swarm_node_preview_changed"},
		{name: "preview of before the node went down", node: "n4", setup: func(f *removeHosts) { f.node("n4").State = "unknown" },
			confirm: func(p nodeRemovePreview) string { return p.Hash }, code: "swarm_node_refused"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, f := newRemoveEnv(t)
			_, p, _ := e.removePreview("root2", tc.node)
			if tc.setup != nil {
				tc.setup(f)
			}
			confirm := p.Hash
			if tc.confirm != nil {
				confirm = tc.confirm(p)
			}
			code, _, body := e.removeNode("root2", tc.node, confirm)
			if code != http.StatusConflict || !strings.Contains(body, `"code":"`+tc.code+`"`) {
				t.Fatalf("%d: %s", code, body)
			}
			if u, l, r := f.sent(); u+l+r != 0 {
				t.Fatalf("a refused remove sent %d updates, %d leaves, %d removes", u, l, r)
			}
		})
	}
}

func TestNodeRemoveStopsDrained(t *testing.T) {
	cases := []struct {
		name    string
		setup   func(*removeHosts)
		cancel  bool
		failed  string
		status  operations.Status
		leaves  int
		removes int
	}{
		{name: "tasks never leave", setup: func(f *removeHosts) { f.tasksStay = true }, failed: stepRemoveTasks, status: operations.StatusFailed},
		{name: "cancelled while waiting for the tasks", setup: func(f *removeHosts) { f.tasksStay = true }, cancel: true, status: operations.StatusCancelled},
		{name: "node stays up after the leave", setup: func(f *removeHosts) { f.staysUp = true }, failed: stepRemoveDown, status: operations.StatusFailed, leaves: 1},
		{name: "leave fails", setup: func(f *removeHosts) { f.leaveErr = agents.ErrSwarmWriteRefused }, failed: stepRemoveLeave, status: operations.StatusFailed, leaves: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, f := newRemoveEnv(t)
			tc.setup(f)
			if tc.cancel {
				e.h.nodeRemovePoll = 20 * time.Millisecond
			}
			_, p, _ := e.removePreview("root2", "n2")
			code, started, body := e.removeNode("root2", "n2", p.Hash)
			if code != http.StatusAccepted {
				t.Fatalf("%d: %s", code, body)
			}
			if tc.cancel {
				deadline := time.Now().Add(5 * time.Second)
				for {
					if err := e.h.Operations.Cancel(started.OperationID); err == nil {
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("the task wait never became cancellable")
					}
					time.Sleep(time.Millisecond)
				}
			}
			op := e.waitOp(t, started.OperationID)
			if op.Status != tc.status || tc.failed != "" && stepStatus(op)[tc.failed] != operations.StepFailed {
				t.Fatalf("operation %s %q: %+v", op.Status, op.Error, op.Steps)
			}
			_, l, r := f.sent()
			if l != tc.leaves || r != tc.removes {
				t.Fatalf("leaves %d removes %d", l, r)
			}
			if f.node("n2") == nil || f.node("n2").Availability != agents.NodeDrain {
				t.Fatal("the node is not left drained")
			}
			if tc.failed != "" && !strings.Contains(op.Error, "drained") {
				t.Fatalf("error %q does not say the node stays drained", op.Error)
			}
		})
	}
}

func TestNodeRemoveBusy(t *testing.T) {
	e, f := newRemoveEnv(t)
	_, p, _ := e.removePreview("root2", "n2")
	release, err := e.h.StackLocks.TryLock(stacklock.JoinKey("a1"), stacklock.OpNodeJoin)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	code, _, body := e.removeNode("root2", "n2", p.Hash)
	if code != http.StatusConflict || !strings.Contains(body, "stack_busy") {
		t.Fatalf("%d: %s", code, body)
	}
	if u, l, r := f.sent(); u+l+r != 0 {
		t.Fatal("a busy remove changed the Swarm")
	}
	release()
	if _, err := e.h.StackLocks.TryLock(stacklock.ClusterKey("c1", "nodes"), stacklock.OpNodeAvailability); err != nil {
		t.Fatalf("the busy remove kept the cluster lock: %v", err)
	}
}

// Removing and rotating need clusters.nodes, which only a global role
// holds; the preview is open to viewers of the cluster.
func TestNodeRemoveAccess(t *testing.T) {
	e, f := newRemoveEnv(t)
	c1 := rbac.Scope{Type: rbac.ScopeCluster, Host: "c1"}
	e.role("cluster-host-admin", []rbac.Perm{rbac.PermHostsView, rbac.PermHostsUpdate, rbac.PermClustersNodes}, c1)
	e.user("cadmin", "cluster-host-admin")
	e.user("viewer1", "viewer")
	if code, _, body := e.removePreview("viewer1", "n2"); code != http.StatusOK {
		t.Fatalf("viewer preview %d: %s", code, body)
	}
	_, p, _ := e.removePreview("root2", "n2")
	for _, u := range []string{"cadmin", "viewer1"} {
		if code, _, body := e.removeNode(u, "n2", p.Hash); code != http.StatusForbidden {
			t.Fatalf("%s remove %d: %s", u, code, body)
		}
		rr := e.do(http.MethodPost, "/api/v1/clusters/c1/nodes/join/tokens/rotate", e.login(u).AccessToken, nil)
		if rr.Code != http.StatusForbidden {
			t.Fatalf("%s rotate %d: %s", u, rr.Code, rr.Body)
		}
	}
	if u, l, r := f.sent(); u+l+r != 0 || f.rotations != 0 {
		t.Fatal("a denied call changed the Swarm")
	}
}

func TestRotateJoinTokens(t *testing.T) {
	e, f := newRemoveEnv(t)
	rr := e.do(http.MethodPost, "/api/v1/clusters/c1/nodes/join/tokens/rotate", e.login("root2").AccessToken, nil)
	if rr.Code != http.StatusOK || f.rotations != 1 || !strings.Contains(rr.Body.String(), `"manager":"local"`) {
		t.Fatalf("%d: %s", rr.Code, rr.Body)
	}
	if e.auditCount("cluster.join_tokens_rotate") != 1 {
		t.Fatal("no audit entry")
	}
	release, err := e.h.StackLocks.TryLock(stacklock.ClusterKey("c1", "nodes"), stacklock.OpNodeJoin)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	rr = e.do(http.MethodPost, "/api/v1/clusters/c1/nodes/join/tokens/rotate", e.login("root2").AccessToken, nil)
	if rr.Code != http.StatusConflict || f.rotations != 1 {
		t.Fatalf("rotation during a join: %d %s", rr.Code, rr.Body)
	}
}

// An agent error that quotes a join token never reaches the answer or
// the audit log.
func TestRotateJoinTokensScrubsTheError(t *testing.T) {
	e, f := newRemoveEnv(t)
	f.rotateErr = errors.New("rpc error: invalid token " + joinTestToken)
	rr := e.do(http.MethodPost, "/api/v1/clusters/c1/nodes/join/tokens/rotate", e.login("root2").AccessToken, nil)
	if rr.Code != http.StatusBadGateway || strings.Contains(rr.Body.String(), "SWMTKN") {
		t.Fatalf("%d: %s", rr.Code, rr.Body)
	}
	var details string
	if err := e.db.QueryRow(`SELECT details FROM audit_log WHERE action = 'cluster.join_tokens_rotate'`).Scan(&details); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(details, "SWMTKN") || !strings.Contains(details, "[join token]") {
		t.Fatalf("audit %s", details)
	}
}

type noPlacement struct{ *removeHosts }

func (noPlacement) SwarmPlacement(context.Context, string) (agents.SwarmPlacementResp, error) {
	return agents.SwarmPlacementResp{}, host.ErrAgentNoSwarmNodesWrite
}

func TestNodeRemoveNamesTheRemoveForOldAgents(t *testing.T) {
	e, f := newRemoveEnv(t)
	e.h.SwarmOps = noPlacement{f}
	code, _, body := e.removePreview("root2", "n2")
	if code != http.StatusServiceUnavailable || !strings.Contains(body, "agent_too_old") || !strings.Contains(body, "too old to remove nodes") || strings.Contains(body, "availability") {
		t.Errorf("%d: %s", code, body)
	}
}
