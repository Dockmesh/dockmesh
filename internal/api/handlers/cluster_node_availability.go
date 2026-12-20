package handlers

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"

	"github.com/go-chi/chi/v5"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/clusters"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/stacklock"
	"github.com/dockmesh/dockmesh/internal/swarmplace"
)

type swarmNodeOps interface {
	SwarmPlacement(ctx context.Context, hostID string) (agents.SwarmPlacementResp, error)
	SwarmNodeUpdate(ctx context.Context, hostID string, req agents.SwarmNodeUpdateReq) (agents.SwarmNodeUpdateResp, error)
}

func (h *Handlers) swarmNodes() swarmNodeOps {
	if a, ok := h.swarm().(swarmNodeOps); ok {
		return a
	}
	return h.Hosts
}

// Refusals the server adds to the preview's own.
const (
	refuseNoQuorum    = "no_quorum"
	refuseUnreachable = "unreachable"
)

// nodeOutside counts what a Swarm drain leaves alone on the node's host.
type nodeOutside struct {
	HostID     string `json:"host_id"`
	Containers int    `json:"containers"`
}

type nodeAvailabilityPreview struct {
	ClusterID string `json:"cluster_id"`
	Manager   string `json:"manager"`
	swarmplace.Preview
	Hash string `json:"hash"`
	// HiddenServices counts the affected services of a caller without
	// stacks.view on the cluster, who gets no names.
	HiddenServices int          `json:"hidden_services,omitempty"`
	Outside        *nodeOutside `json:"outside,omitempty"`
}

type nodeAvailabilityRequest struct {
	Availability string `json:"availability"`
	Confirm      string `json:"confirm,omitempty"`
}

type nodeAvailabilityResponse struct {
	ClusterID string `json:"cluster_id"`
	NodeID    string `json:"node_id"`
	Hostname  string `json:"hostname,omitempty"`
	From      string `json:"from"`
	To        string `json:"to"`
	Manager   string `json:"manager"`
}

func validNodeID(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for _, r := range s {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') {
			return false
		}
	}
	return true
}

func nodeAvailabilityInput(w http.ResponseWriter, r *http.Request) (string, nodeAvailabilityRequest, bool) {
	node := chi.URLParam(r, "node")
	if !validNodeID(node) {
		writeError(w, http.StatusBadRequest, "invalid node id")
		return "", nodeAvailabilityRequest{}, false
	}
	var req nodeAvailabilityRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return "", nodeAvailabilityRequest{}, false
	}
	if !agents.ValidAvailability(req.Availability) {
		writeError(w, http.StatusBadRequest, "availability must be active, pause or drain")
		return "", nodeAvailabilityRequest{}, false
	}
	return node, req, true
}

// previewNodeAvailability reads the cluster through the first manager that
// can change a node and predicts the change there. The manager is the one
// the change then goes to, so preview and change see the same Swarm.
func (h *Handlers) previewNodeAvailability(w http.ResponseWriter, r *http.Request, clusterID, node, to string) (nodeAvailabilityPreview, agents.SwarmPlacementResp, bool) {
	var out nodeAvailabilityPreview
	var place agents.SwarmPlacementResp
	if h.Clusters == nil || h.Hosts == nil && h.SwarmOps == nil {
		writeError(w, http.StatusServiceUnavailable, "clusters are not available")
		return out, place, false
	}
	c, err := h.Clusters.Get(r.Context(), clusterID)
	if err != nil {
		writeClusterReadError(w, err)
		return out, place, false
	}
	if c.Status != nil && (c.Status.State == clusters.StateNoQuorum || c.Status.State == clusters.StateUnreachable) {
		refused := refuseNoQuorum
		msg := "the cluster has no quorum; node availability can't change until a majority of managers is back"
		if c.Status.State == clusters.StateUnreachable {
			refused, msg = refuseUnreachable, "no manager of the cluster can be reached; node availability can't change now"
		}
		writeJSON(w, http.StatusConflict, map[string]string{"error": msg, "code": "swarm_node_refused", "refused": refused})
		return out, place, false
	}
	managers, err := h.Clusters.WriteHosts(r.Context(), clusterID)
	if err != nil {
		writeSwarmNodeError(w, err)
		return out, place, false
	}
	for _, m := range managers {
		place, err = h.swarmNodes().SwarmPlacement(r.Context(), m)
		if err == nil {
			out.Manager = m
			break
		}
		if !placementNotSent(err) {
			break
		}
	}
	if err != nil {
		writeSwarmNodeError(w, err)
		return out, place, false
	}
	p, err := swarmplace.Compute(place, node, to)
	if errors.Is(err, swarmplace.ErrNodeNotFound) {
		writeError(w, http.StatusNotFound, err.Error())
		return out, place, false
	} else if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return out, place, false
	}
	out.ClusterID, out.Preview, out.Hash = clusterID, p, p.Hash()
	if to == agents.NodeDrain {
		out.Outside = h.containersOutsideSwarm(r, c, node)
	}
	return out, place, true
}

// placementNotSent reports a manager that can't answer the placement read
// at all, so the next one is tried.
func placementNotSent(err error) bool {
	return errors.Is(err, host.ErrAgentOffline) || errors.Is(err, agents.ErrNotSwarmManager) ||
		errors.Is(err, host.ErrAgentNoSwarmNodesWrite) || errors.Is(err, host.ErrNoDocker)
}

// containersOutsideSwarm counts the running containers on the node's host
// that are no Swarm task; nil when the node has no agent, it can't be
// asked, or the caller may not view that host (a cluster role doesn't
// cover its node hosts).
func (h *Handlers) containersOutsideSwarm(r *http.Request, c clusters.Cluster, node string) *nodeOutside {
	ctx := r.Context()
	hostID := clusters.HostOfNode(c)[node]
	if hostID == "" || h.Hosts == nil || !middleware.AllowedOn(ctx, rbac.PermHostsView, h.hostScopeReq(hostID)) {
		return nil
	}
	target, err := h.Hosts.Pick(hostID)
	if err != nil {
		return nil
	}
	list, err := target.ListContainers(ctx, false)
	if err != nil {
		slog.Debug("count containers outside swarm", "host", hostID, "err", err)
		return nil
	}
	out := &nodeOutside{HostID: hostID}
	for _, ct := range list {
		if ct.Labels[labelSwarmTaskID] == "" {
			out.Containers++
		}
	}
	return out
}

// redactPreview drops the service names, stacks and mount paths for a
// caller without stacks.view on the cluster; the outcome counts stay.
func redactPreview(r *http.Request, p nodeAvailabilityPreview) nodeAvailabilityPreview {
	if middleware.AllowedOn(r.Context(), rbac.PermStacksView, rbac.Resource{ClusterID: p.ClusterID}) {
		return p
	}
	p.HiddenServices = len(p.Services)
	p.Services = []swarmplace.ServiceImpact{}
	p.Data = []swarmplace.DataWarning{}
	return p
}

// ClusterNodeAvailabilityPreview predicts what setting a node to active,
// pause or drain does: for a drain, where each service's tasks on the
// node can go, which data stays behind and what is refused.
//
//	POST /api/v1/clusters/{id}/nodes/{node}/availability/preview
func (h *Handlers) ClusterNodeAvailabilityPreview(w http.ResponseWriter, r *http.Request) {
	node, req, ok := nodeAvailabilityInput(w, r)
	if !ok {
		return
	}
	p, _, ok := h.previewNodeAvailability(w, r, chi.URLParam(r, "id"), node, req.Availability)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, redactPreview(r, p))
}

// SetClusterNodeAvailability sets a node to active, pause or drain. A
// drain needs the hash of the preview the caller confirmed; a change that
// would leave no active node, or one while the cluster has no quorum, is
// refused.
//
//	POST /api/v1/clusters/{id}/nodes/{node}/availability
func (h *Handlers) SetClusterNodeAvailability(w http.ResponseWriter, r *http.Request) {
	node, req, ok := nodeAvailabilityInput(w, r)
	if !ok {
		return
	}
	clusterID := chi.URLParam(r, "id")
	if h.StackLocks == nil {
		writeError(w, http.StatusServiceUnavailable, "locks are not available")
		return
	}
	// The last-active-node rule spans the cluster, so two changes of
	// different nodes must not both pass it; the node key also keeps out
	// other operations on this one node.
	clusterRelease, err := h.StackLocks.TryLock(stacklock.ClusterKey(clusterID, "nodes"), stacklock.OpNodeAvailability)
	if err != nil {
		writeStackBusy(w, err)
		return
	}
	defer clusterRelease()
	release, err := h.StackLocks.TryLock(stacklock.ClusterKey(clusterID, "node:"+node), stacklock.OpNodeAvailability)
	if err != nil {
		writeStackBusy(w, err)
		return
	}
	defer release()
	p, place, ok := h.previewNodeAvailability(w, r, clusterID, node, req.Availability)
	if !ok {
		return
	}
	if p.Refused != "" {
		writeJSON(w, http.StatusConflict, map[string]any{"error": refusedText(p.Refused), "code": "swarm_node_refused", "refused": p.Refused})
		return
	}
	if req.Availability == agents.NodeDrain && req.Confirm != p.Hash {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":   "the drain preview changed since it was confirmed; check it again",
			"code":    "swarm_node_preview_changed",
			"preview": redactPreview(r, p),
		})
		return
	}
	ureq := agents.SwarmNodeUpdateReq{NodeID: node, From: p.From, Availability: req.Availability}
	_, err = h.swarmNodes().SwarmNodeUpdate(context.WithoutCancel(r.Context()), p.Manager, ureq)
	details := map[string]any{
		"node": node, "hostname": p.Hostname, "from": p.From, "to": req.Availability, "manager": p.Manager,
	}
	if req.Availability == agents.NodeDrain {
		details["confirmed"] = p.Hash
		details["services"] = len(p.Services)
		details["services_without_node"] = countOutcome(p.Services, swarmplace.OutcomeNoNode)
		details["services_partly_placed"] = countOutcome(p.Services, swarmplace.OutcomePartial)
		details["data_warnings"] = len(p.Data)
	}
	if err != nil {
		details["error"] = err.Error()
		h.auditDetached(r, audit.ActionClusterNodeAvailability, clusterID, details)
		writeSwarmNodeError(w, err)
		return
	}
	h.auditDetached(r, audit.ActionClusterNodeAvailability, clusterID, details)
	nodes := slices.Clone(place.Nodes)
	for i := range nodes {
		if nodes[i].ID == node {
			nodes[i].Availability = req.Availability
		}
	}
	h.Clusters.NodeAvailabilityChanged(context.WithoutCancel(r.Context()), clusterID, nodes)
	writeJSON(w, http.StatusOK, nodeAvailabilityResponse{
		ClusterID: clusterID, NodeID: node, Hostname: p.Hostname, From: p.From, To: req.Availability, Manager: p.Manager,
	})
}

func countOutcome(list []swarmplace.ServiceImpact, outcome string) int {
	n := 0
	for _, s := range list {
		if s.Outcome == outcome {
			n++
		}
	}
	return n
}

func refusedText(code string) string {
	switch code {
	case swarmplace.RefuseUnchanged:
		return "the node already has this availability"
	case swarmplace.RefuseLastActive:
		return "this is the last active node that is ready; the Swarm would have no node left to run tasks on"
	}
	return "the change is refused"
}

func writeSwarmNodeError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, host.ErrAgentNoSwarmNodesWrite):
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error(), "code": "agent_too_old"})
	case errors.Is(err, clusters.ErrNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	default:
		writeSwarmWriteError(w, err)
	}
}
