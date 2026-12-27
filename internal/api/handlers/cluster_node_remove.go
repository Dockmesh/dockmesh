package handlers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/clusters"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/operations"
	"github.com/dockmesh/dockmesh/internal/stacklock"
	"github.com/dockmesh/dockmesh/internal/swarmplace"
)

// swarmRemoveOps is what a worker remove and a join token rotation need
// from the host registry.
type swarmRemoveOps interface {
	SwarmNodeList(ctx context.Context, id string) (agents.SwarmNodesResp, error)
	SwarmPlacement(ctx context.Context, hostID string) (agents.SwarmPlacementResp, error)
	SwarmNodeUpdate(ctx context.Context, hostID string, req agents.SwarmNodeUpdateReq) (agents.SwarmNodeUpdateResp, error)
	SwarmRemoveSupport(id string) error
	SwarmLeave(ctx context.Context, id string, req agents.SwarmLeaveReq) (agents.SwarmLeaveResp, error)
	SwarmNodeRemove(ctx context.Context, id string, req agents.SwarmNodeRemoveReq) (agents.SwarmNodeRemoveResp, error)
	SwarmJoinRotate(ctx context.Context, id string) (agents.SwarmJoinRotateResp, error)
}

func (h *Handlers) swarmRemover() swarmRemoveOps {
	if a, ok := h.swarm().(swarmRemoveOps); ok {
		return a
	}
	return h.Hosts
}

// How a node leaves the Swarm.
const (
	// removeModeLeave drains the node, has its agent leave the Swarm and
	// removes it from the node list once it is down.
	removeModeLeave = "leave"
	// removeModeDown removes a node that is down from the node list.
	removeModeDown = "down"
)

// Why a node can't be removed, in the preview's refused field.
const (
	removeRefuseManager  = "manager"
	removeRefuseRunning  = "node_running"
	removeRefuseAgentOld = "agent_too_old"
)

// Steps of a node remove operation.
const (
	stepRemoveDrain = "drain"
	stepRemoveTasks = "tasks"
	stepRemoveLeave = "leave"
	stepRemoveDown  = "down"
	stepRemoveNode  = "remove"
)

var nodeRemoveSteps = []operations.StepSpec{
	{Key: stepRemoveDrain, Label: "Drain the node"},
	{Key: stepRemoveTasks, Label: "Wait until the node runs no task"},
	{Key: stepRemoveLeave, Label: "Leave the Swarm"},
	{Key: stepRemoveDown, Label: "Wait until the node is down"},
	{Key: stepRemoveNode, Label: "Remove the node from the Swarm"},
}

// How long a remove waits for the node's tasks to stop and for the node
// to be down after it left.
const (
	removeTasksWait = 5 * time.Minute
	removeDownWait  = 60 * time.Second
)

type nodeRemovePreview struct {
	ClusterID    string `json:"cluster_id"`
	Manager      string `json:"manager"`
	NodeID       string `json:"node_id"`
	Hostname     string `json:"hostname,omitempty"`
	Role         string `json:"role"`
	State        string `json:"state,omitempty"`
	Availability string `json:"availability,omitempty"`
	HostID       string `json:"host_id,omitempty"`
	Mode         string `json:"mode,omitempty"`
	Refused      string `json:"refused,omitempty"`
	Reason       string `json:"reason,omitempty"`
	// Drain is what draining the node does; nil when it is drained
	// already or leaves without a drain.
	Drain *nodeAvailabilityPreview `json:"drain,omitempty"`
	Hash  string                   `json:"hash"`

	nodes []agents.SwarmNode
}

type nodeRemoveRequest struct {
	Confirm string `json:"confirm"`
}

type nodeRemoveStarted struct {
	ClusterID   string `json:"cluster_id"`
	NodeID      string `json:"node_id"`
	Hostname    string `json:"hostname,omitempty"`
	Mode        string `json:"mode"`
	OperationID string `json:"operation_id,omitempty"`
}

func refuseRemove(p *nodeRemovePreview, code, reason string) {
	if p.Refused == "" {
		p.Refused, p.Reason = code, reason
	}
}

func (p *nodeRemovePreview) hash() string {
	drain := ""
	if p.Drain != nil {
		drain = p.Drain.Hash
	}
	b, err := json.Marshal([]string{p.NodeID, p.Role, p.State, p.Availability, p.HostID, p.Mode, p.Refused, drain})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// errNodeRemoveTooOld is host.ErrAgentNoSwarmNodesWrite worded for a
// remove; the node routes answer both with agent_too_old.
type errNodeRemoveTooOld struct{}

func (errNodeRemoveTooOld) Error() string {
	return "the manager agent is too old to remove nodes; update it"
}
func (errNodeRemoveTooOld) Unwrap() error { return host.ErrAgentNoSwarmNodesWrite }

// removeManagerFor picks the first manager that reads the placement and
// removes nodes; place is its read.
func (h *Handlers) removeManagerFor(ctx context.Context, clusterID string) (string, agents.SwarmPlacementResp, error) {
	ops := h.swarmRemover()
	managers, err := h.Clusters.WriteHosts(ctx, clusterID)
	if err != nil {
		return "", agents.SwarmPlacementResp{}, err
	}
	last := clusters.ErrNoWriter
	for _, m := range managers {
		place, err := ops.SwarmPlacement(ctx, m)
		if err != nil {
			last = err
			if placementNotSent(err) {
				continue
			}
			break
		}
		if err := ops.SwarmRemoveSupport(m); err != nil {
			last = err
			continue
		}
		return m, place, nil
	}
	if errors.Is(last, host.ErrAgentNoSwarmNodeRemove) || errors.Is(last, host.ErrAgentNoSwarmNodesWrite) {
		last = errNodeRemoveTooOld{}
	}
	return "", agents.SwarmPlacementResp{}, last
}

// previewNodeRemove decides how node can leave the cluster: a worker with
// a Dockmesh agent is drained and leaves; a worker that is down is only
// removed from the node list; anything else is refused. ok is false after
// an error was written.
func (h *Handlers) previewNodeRemove(w http.ResponseWriter, r *http.Request, clusterID, node string) (nodeRemovePreview, bool) {
	ctx := r.Context()
	p := nodeRemovePreview{ClusterID: clusterID, NodeID: node}
	if h.Clusters == nil || h.Hosts == nil && h.SwarmOps == nil {
		writeError(w, http.StatusServiceUnavailable, "clusters are not available")
		return p, false
	}
	c, err := h.Clusters.Get(ctx, clusterID)
	if err != nil {
		writeClusterReadError(w, err)
		return p, false
	}
	if writeQuorumRefusal(w, c, "no node can be removed") {
		return p, false
	}
	manager, place, err := h.removeManagerFor(ctx, clusterID)
	if err != nil {
		writeSwarmNodeError(w, err)
		return p, false
	}
	i := slices.IndexFunc(place.Nodes, func(n agents.SwarmNode) bool { return n.ID == node })
	if i < 0 {
		writeError(w, http.StatusNotFound, swarmplace.ErrNodeNotFound.Error())
		return p, false
	}
	n := place.Nodes[i]
	p.Manager, p.nodes = manager, place.Nodes
	p.Hostname, p.Role, p.State, p.Availability = n.Hostname, n.Role, n.State, n.Availability
	p.HostID = clusters.HostOfNode(c)[node]
	ops := h.swarmRemover()
	switch {
	case n.Role == clusters.RoleManager:
		refuseRemove(&p, removeRefuseManager, "Managers can't be removed here. Demote it first (docker node demote).")
	case n.State == "down":
		p.Mode = removeModeDown
	case p.HostID == "":
		refuseRemove(&p, removeRefuseRunning, "The node is still running. Install the Dockmesh agent on it or run docker swarm leave there first.")
	default:
		if err := ops.SwarmRemoveSupport(p.HostID); err != nil {
			if errors.Is(err, host.ErrAgentNoSwarmNodeRemove) {
				refuseRemove(&p, removeRefuseAgentOld, "The agent on this node is too old to leave the Swarm. Update it, or run docker swarm leave there and remove the node once it is down.")
			} else {
				refuseRemove(&p, removeRefuseRunning, "The node is still running and its agent can't be reached. Start the agent, or run docker swarm leave there first.")
			}
			break
		}
		p.Mode = removeModeLeave
		if n.Availability == agents.NodeDrain {
			break
		}
		dp, err := swarmplace.Compute(place, node, agents.NodeDrain)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return p, false
		}
		if dp.Refused == swarmplace.RefuseLastActive {
			p.Mode = ""
			refuseRemove(&p, swarmplace.RefuseLastActive, refusedText(dp.Refused))
		}
		d := redactPreview(r, nodeAvailabilityPreview{ClusterID: clusterID, Manager: manager, Preview: dp, Hash: dp.Hash(), Outside: h.containersOutsideSwarm(r, c, node)})
		p.Drain = &d
	}
	p.Hash = p.hash()
	return p, true
}

// writeQuorumRefusal answers 409 when cluster c has no quorum or no
// manager can be reached; what names the refused action.
func writeQuorumRefusal(w http.ResponseWriter, c clusters.Cluster, what string) bool {
	if c.Status == nil {
		return false
	}
	var refused, msg string
	switch c.Status.State {
	case clusters.StateNoQuorum:
		refused, msg = refuseNoQuorum, "the cluster has no quorum; "+what+" until a majority of managers is back"
	case clusters.StateUnreachable:
		refused, msg = refuseUnreachable, "no manager of the cluster can be reached; "+what+" now"
	default:
		return false
	}
	writeJSON(w, http.StatusConflict, map[string]string{"error": msg, "code": "swarm_node_refused", "refused": refused})
	return true
}

func nodeRemoveInput(w http.ResponseWriter, r *http.Request) (string, bool) {
	node := chi.URLParam(r, "node")
	if !validNodeID(node) {
		writeError(w, http.StatusBadRequest, "invalid node id")
		return "", false
	}
	return node, true
}

// ClusterNodeRemovePreview tells how a node would leave the cluster, or
// why it can't: a worker with an agent is drained (with the drain's
// preview) and leaves, a worker that is down is removed from the list.
//
//	POST /api/v1/clusters/{id}/nodes/{node}/remove/preview
func (h *Handlers) ClusterNodeRemovePreview(w http.ResponseWriter, r *http.Request) {
	node, ok := nodeRemoveInput(w, r)
	if !ok {
		return
	}
	p, ok := h.previewNodeRemove(w, r, chi.URLParam(r, "id"), node)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, p)
}

// RemoveClusterNode takes a worker out of the Swarm as the confirmed
// preview said. The work runs as an operation the caller follows; the
// answer only names it. Its host stays in Dockmesh as a standalone host.
//
//	POST /api/v1/clusters/{id}/nodes/{node}/remove
func (h *Handlers) RemoveClusterNode(w http.ResponseWriter, r *http.Request) {
	node, ok := nodeRemoveInput(w, r)
	if !ok {
		return
	}
	var req nodeRemoveRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	clusterID := chi.URLParam(r, "id")
	if h.StackLocks == nil {
		writeError(w, http.StatusServiceUnavailable, "locks are not available")
		return
	}
	var releases []func()
	releaseAll := func() {
		for _, rel := range slices.Backward(releases) {
			rel()
		}
	}
	nodeRelease, err := h.StackLocks.TryLock(stacklock.ClusterKey(clusterID, "node:"+node), stacklock.OpNodeRemove)
	if err != nil {
		writeStackBusy(w, err)
		return
	}
	releases = append(releases, nodeRelease)
	nodesRelease, err := h.StackLocks.TryLock(stacklock.ClusterKey(clusterID, "nodes"), stacklock.OpNodeRemove)
	if err != nil {
		releaseAll()
		writeStackBusy(w, err)
		return
	}
	abort := func() {
		nodesRelease()
		releaseAll()
	}
	p, ok := h.previewNodeRemove(w, r, clusterID, node)
	if !ok {
		abort()
		return
	}
	if p.Refused != "" {
		abort()
		writeJSON(w, http.StatusConflict, map[string]any{"error": p.Reason, "code": "swarm_node_refused", "refused": p.Refused, "preview": p})
		return
	}
	if req.Confirm != p.Hash {
		abort()
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":   "the node changed since the remove was previewed; check it again",
			"code":    "swarm_node_preview_changed",
			"preview": p,
		})
		return
	}
	if p.Mode == removeModeLeave {
		hostRelease, err := h.StackLocks.TryLock(stacklock.JoinKey(p.HostID), stacklock.OpNodeRemove)
		if err != nil {
			abort()
			writeStackBusy(w, err)
			return
		}
		releases = append(releases, hostRelease)
	}
	target := p.Hostname
	if target == "" {
		target = p.NodeID
	}
	op := h.Operations.Start(r.Context(), operations.Spec{
		Kind:   opClusterNodeRemove,
		Target: target,
		Ref:    clusterNodeRef(clusterID, node),
		Actor:  opActor(r.Context()),
		Steps:  nodeRemoveSteps,
	})
	// The work outlives this request; the copy keeps the caller for the
	// audit entry.
	ar := r.WithContext(context.WithoutCancel(r.Context()))
	go func() {
		defer releaseAll()
		h.runNodeRemove(ar, op, p, nodesRelease)
	}()
	writeJSON(w, http.StatusAccepted, nodeRemoveStarted{
		ClusterID: clusterID, NodeID: node, Hostname: p.Hostname, Mode: p.Mode, OperationID: op.ID(),
	})
}

func clusterNodeRef(clusterID, node string) string { return "cluster:" + clusterID + "/node:" + node }

// removePolls returns the poll interval and the two waits of a remove.
func (h *Handlers) removePolls() (poll, tasks, down time.Duration) {
	if h.nodeRemovePoll > 0 {
		return h.nodeRemovePoll, h.nodeRemovePoll * 50, h.nodeRemovePoll * 30
	}
	return 3 * time.Second, removeTasksWait, removeDownWait
}

// runNodeRemove does the remove p describes and reports it as op. The
// node stays drained when any step after the drain fails or the user
// cancels the wait for its tasks; nodesRelease ends the cluster-wide hold
// once the drain is done.
func (h *Handlers) runNodeRemove(r *http.Request, op *operations.Op, p nodeRemovePreview, nodesRelease func()) {
	ctx := r.Context()
	ops := h.swarmRemover()
	done := []string{}
	details := map[string]any{
		"node": p.NodeID, "hostname": p.Hostname, "host": p.HostID, "manager": p.Manager,
		"mode": p.Mode, "forced": false,
	}
	var err error
	defer func() {
		op.Finish(err)
		details["steps"] = done
		if err != nil {
			details["error"] = err.Error()
		}
		h.auditDetached(r, audit.ActionClusterNodeRemove, p.ClusterID, details)
	}()
	fail := func(step string, e error) {
		err = e
		op.StepFail(step, e)
	}
	nodesReleased := false
	releaseNodes := func() {
		if !nodesReleased {
			nodesReleased = true
			nodesRelease()
		}
	}
	defer releaseNodes()

	if p.Mode == removeModeLeave {
		op.StepStart(stepRemoveDrain, "")
		if p.Availability == agents.NodeDrain {
			op.StepSkip(stepRemoveDrain, "already drained")
		} else {
			_, e := ops.SwarmNodeUpdate(ctx, p.Manager, agents.SwarmNodeUpdateReq{NodeID: p.NodeID, From: p.Availability, Availability: agents.NodeDrain})
			if e != nil {
				fail(stepRemoveDrain, fmt.Errorf("drain the node: %s", agents.AgentText(e.Error())))
				return
			}
			nodes := slices.Clone(p.nodes)
			for i := range nodes {
				if nodes[i].ID == p.NodeID {
					nodes[i].Availability = agents.NodeDrain
				}
			}
			h.Clusters.NodeAvailabilityChanged(ctx, p.ClusterID, nodes)
			done = append(done, stepRemoveDrain)
			op.StepDone(stepRemoveDrain, "")
		}
		releaseNodes()

		if e := h.waitNodeTasks(ctx, op, p); e != nil {
			fail(stepRemoveTasks, e)
			return
		}
		done = append(done, stepRemoveTasks)

		op.StepStart(stepRemoveLeave, "")
		_, e := ops.SwarmLeave(ctx, p.HostID, agents.SwarmLeaveReq{NodeID: p.NodeID})
		if e != nil {
			fail(stepRemoveLeave, fmt.Errorf("the node could not leave the Swarm; it stays drained: %s", agents.AgentText(e.Error())))
			return
		}
		done = append(done, stepRemoveLeave)
		op.StepDone(stepRemoveLeave, "")

		absent, e := h.waitNodeDown(ctx, op, p)
		if e != nil {
			fail(stepRemoveDown, e)
			return
		}
		done = append(done, stepRemoveDown)
		if absent {
			op.StepSkip(stepRemoveNode, "the node is no longer in the Swarm")
			h.reconcileAfterRemove(ctx, p)
			return
		}
	} else {
		releaseNodes()
		for _, s := range []string{stepRemoveDrain, stepRemoveTasks, stepRemoveLeave, stepRemoveDown} {
			op.StepSkip(s, "the node is down")
		}
	}

	op.StepStart(stepRemoveNode, "")
	res, e := ops.SwarmNodeRemove(ctx, p.Manager, agents.SwarmNodeRemoveReq{NodeID: p.NodeID})
	if e != nil {
		fail(stepRemoveNode, fmt.Errorf("remove the node: %s", agents.AgentText(e.Error())))
		return
	}
	done = append(done, stepRemoveNode)
	if res.Absent {
		op.StepDone(stepRemoveNode, "the node was no longer in the Swarm")
	} else {
		op.StepDone(stepRemoveNode, "")
	}
	h.reconcileAfterRemove(ctx, p)
}

// waitNodeTasks waits until no task meant to run is on the node. The
// user may cancel the wait; the node then stays drained.
func (h *Handlers) waitNodeTasks(ctx context.Context, op *operations.Op, p nodeRemovePreview) error {
	op.StepStart(stepRemoveTasks, "")
	wctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	op.AllowCancel(stop)
	defer op.DisallowCancel(wctx)
	poll, wait, _ := h.removePolls()
	deadline := time.Now().Add(wait)
	first := -1
	for {
		left, err := h.tasksOnNode(wctx, p)
		if err == nil {
			if first < 0 {
				first = left
			}
			if left == 0 {
				op.StepDone(stepRemoveTasks, "")
				return nil
			}
			op.StepProgress(stepRemoveTasks, float64(first-min(left, first))/float64(max(first, 1)), fmt.Sprintf("%d tasks left", left))
		}
		if time.Now().After(deadline) {
			if err != nil {
				return fmt.Errorf("the node's tasks could not be read; it stays drained: %s", agents.AgentText(err.Error()))
			}
			return fmt.Errorf("the node still runs %d tasks after %s; it stays drained", left, wait.Round(time.Second))
		}
		select {
		case <-wctx.Done():
			if c := context.Cause(wctx); errors.Is(c, operations.ErrCancelled) {
				return c
			}
			return wctx.Err()
		case <-time.After(poll):
		}
	}
}

func (h *Handlers) tasksOnNode(ctx context.Context, p nodeRemovePreview) (int, error) {
	rctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	place, err := h.swarmRemover().SwarmPlacement(rctx, p.Manager)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, t := range place.Tasks {
		if t.NodeID == p.NodeID {
			n++
		}
	}
	return n, nil
}

// waitNodeDown waits until the manager lists the node as down after it
// left. absent is set when the node is no longer listed at all.
func (h *Handlers) waitNodeDown(ctx context.Context, op *operations.Op, p nodeRemovePreview) (absent bool, err error) {
	op.StepStart(stepRemoveDown, "")
	poll, _, wait := h.removePolls()
	deadline := time.Now().Add(wait)
	state := ""
	for {
		rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		list, lerr := h.swarmRemover().SwarmNodeList(rctx, p.Manager)
		cancel()
		if lerr == nil {
			i := slices.IndexFunc(list.Nodes, func(n agents.SwarmNode) bool { return n.ID == p.NodeID })
			if i < 0 {
				op.StepDone(stepRemoveDown, "the node is no longer listed")
				return true, nil
			}
			state = list.Nodes[i].State
			if state == "down" {
				op.StepDone(stepRemoveDown, "")
				return false, nil
			}
			op.StepDetail(stepRemoveDown, "state "+state)
		}
		if time.Now().After(deadline) {
			if state == "" {
				state = "unknown"
			}
			return false, fmt.Errorf("the node left, but the Swarm still lists it as %s; it stays drained, remove it again once it is down", state)
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(poll):
		}
	}
}

// reconcileAfterRemove ends the host's membership now rather than on the
// next detection.
func (h *Handlers) reconcileAfterRemove(ctx context.Context, p nodeRemovePreview) {
	rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := h.Clusters.Reconcile(rctx); err != nil {
		slog.Warn("cluster reconcile after node remove", "cluster", p.ClusterID, "node", p.NodeID, "err", err)
	}
}

type joinTokensRotated struct {
	ClusterID string `json:"cluster_id"`
	Manager   string `json:"manager"`
}

// RotateClusterJoinTokens replaces the cluster's worker and manager join
// tokens. Nodes already in the Swarm stay; a token copied before no
// longer joins.
//
//	POST /api/v1/clusters/{id}/nodes/join/tokens/rotate
func (h *Handlers) RotateClusterJoinTokens(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	clusterID := chi.URLParam(r, "id")
	if h.Clusters == nil || h.Hosts == nil && h.SwarmOps == nil {
		writeError(w, http.StatusServiceUnavailable, "clusters are not available")
		return
	}
	if h.StackLocks == nil {
		writeError(w, http.StatusServiceUnavailable, "locks are not available")
		return
	}
	release, err := h.StackLocks.TryLock(stacklock.ClusterKey(clusterID, "nodes"), stacklock.OpJoinTokensRotate)
	if err != nil {
		writeStackBusy(w, err)
		return
	}
	defer release()
	c, err := h.Clusters.Get(ctx, clusterID)
	if err != nil {
		writeClusterReadError(w, err)
		return
	}
	if writeQuorumRefusal(w, c, "the join tokens can't be rotated") {
		return
	}
	managers, err := h.Clusters.WriteHosts(ctx, clusterID)
	if err != nil {
		writeSwarmNodeError(w, err)
		return
	}
	ops := h.swarmRemover()
	ctx = context.WithoutCancel(ctx)
	err = clusters.ErrNoWriter
	manager := ""
	for _, m := range managers {
		var res agents.SwarmJoinRotateResp
		res, err = ops.SwarmJoinRotate(ctx, m)
		if err == nil && !res.Rotated {
			err = errors.New("the manager did not confirm the rotation")
		}
		if err == nil {
			manager = m
			break
		}
		if !errors.Is(err, host.ErrAgentOffline) && !errors.Is(err, host.ErrAgentNoJoinRotate) &&
			!errors.Is(err, agents.ErrNotSwarmManager) && !errors.Is(err, host.ErrNoDocker) {
			break
		}
	}
	details := map[string]any{"manager": manager}
	if err != nil {
		clean := &agentError{msg: agents.AgentText(err.Error()), err: err}
		details["error"] = clean.msg
		h.auditDetached(r, audit.ActionClusterJoinTokensRotate, clusterID, details)
		if errors.Is(err, host.ErrAgentNoJoinRotate) {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": clean.msg, "code": "agent_too_old"})
			return
		}
		writeSwarmNodeError(w, clean)
		return
	}
	h.auditDetached(r, audit.ActionClusterJoinTokensRotate, clusterID, details)
	writeJSON(w, http.StatusOK, joinTokensRotated{ClusterID: clusterID, Manager: manager})
}

// agentError shows an agent's error as agents.AgentText of it and keeps
// the sentinels it wraps.
type agentError struct {
	msg string
	err error
}

func (e *agentError) Error() string { return e.msg }
func (e *agentError) Unwrap() error { return e.err }
