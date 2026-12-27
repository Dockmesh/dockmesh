package handlers

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/scaling"
	"github.com/dockmesh/dockmesh/internal/stacklock"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

type swarmScaleResponse struct {
	compose.ScaleResult
	ClusterID string `json:"cluster_id"`
	Manager   string `json:"manager"`
	// FileReplicas is set when the compose file sets deploy.replicas: the
	// next deploy sets the service back to it.
	FileReplicas *uint64 `json:"file_replicas,omitempty"`
}

// scaleOnCluster answers a scale of a service of a stack deployed to a
// Swarm cluster and reports whether the stack is one. The host-stack
// guards for container_name and host ports don't apply to a Swarm
// service; the 0..100 limit, the stateful warning and the migration
// guard do.
func (h *Handlers) scaleOnCluster(w http.ResponseWriter, r *http.Request) bool {
	if h.Deployments == nil || h.Clusters == nil {
		return false
	}
	name, service := chi.URLParam(r, "name"), chi.URLParam(r, "service")
	d, err := h.Deployments.Get(r.Context(), name)
	if err != nil || d == nil || d.TargetKind != stacks.TargetCluster {
		return false
	}
	full := name + "_" + service
	if !agents.ValidStackName(name) || !agents.ValidObjectName(full) {
		writeError(w, http.StatusBadRequest, "invalid service name")
		return true
	}
	var req scaleRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return true
	}
	if req.Replicas < 0 || req.Replicas > agents.MaxSwarmReplicas {
		writeError(w, http.StatusBadRequest, "replicas must be between 0 and 100")
		return true
	}
	targetRelease, err := h.StackLocks.TryLock(stacklock.TargetKey(name), stacklock.OpScale)
	if err != nil {
		writeStackBusy(w, err)
		return true
	}
	defer targetRelease()
	if d, err = h.Deployments.Get(r.Context(), name); err != nil || d == nil || d.TargetKind != stacks.TargetCluster {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "stack " + name + " is not deployed to a Swarm cluster", "code": "stack_not_on_cluster"})
		return true
	}
	clusterID := d.TargetID
	res := h.stackTargetReq(stacks.Target{Kind: stacks.TargetCluster, ID: clusterID}, name)
	if !middleware.AllowedOn(r.Context(), rbac.PermStacksDeploy, res) {
		h.writeScopeDenied(w, r, rbac.PermStacksDeploy, res, "stack "+name)
		return true
	}
	release, err := h.StackLocks.TryLock(stacklock.ClusterKey(clusterID, name), stacklock.OpScale)
	if err != nil {
		writeStackBusy(w, err)
		return true
	}
	defer release()
	if h.refuseMigrating(w, r, name) {
		return true
	}
	snap, ok := h.checkSwarmStack(w, r, name)
	if !ok {
		return true
	}
	b, err := h.buildSwarm(r.Context(), name, snap, "", clusterID)
	if err != nil {
		writeSwarmBuildError(w, err)
		return true
	}
	if len(b.plan.Refusals) > 0 {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"error": "the stack can't be deployed to the Swarm right now, so its services can't be scaled", "code": "swarm_refused", "refusals": b.plan.Refusals,
		})
		return true
	}
	// New tasks can start on nodes that ran none before.
	if h.refuseOwnMountsSwarm(w, r, clusterID, name, swarmMounts(b.req)) {
		return true
	}
	var file *agents.SwarmServiceWrite
	for i := range b.req.Services {
		if b.req.Services[i].Spec.Name == full {
			file = &b.req.Services[i]
			break
		}
	}
	reader, err := h.Clusters.ReadHost(r.Context(), clusterID)
	if err != nil {
		writeClusterReadError(w, err)
		return true
	}
	list, err := h.swarm().SwarmServices(r.Context(), reader)
	if err != nil {
		writeClusterReadError(w, err)
		return true
	}
	var svc *agents.SwarmService
	for i := range list.Services {
		if s := list.Services[i]; s.Name == full && s.Stack == name && s.SpecHash != "" {
			svc = &list.Services[i]
			break
		}
	}
	if svc == nil {
		writeError(w, http.StatusNotFound, "no service "+service+" of stack "+name+" on the cluster")
		return true
	}
	if file == nil {
		writeJSON(w, http.StatusConflict, map[string]string{
			"error": "service " + service + " is not in the stack's file; deploy the stack first", "code": "swarm_service_not_in_file",
		})
		return true
	}
	if h.refuseOwnMountsLive(w, r, clusterID, reader, name, svc.ID) {
		return true
	}
	switch svc.UpdateState {
	case "updating", "paused", "rollback_started", "rollback_paused":
		writeJSON(w, http.StatusConflict, map[string]string{
			"error": "the update of service " + service + " is not finished; resume, roll back or deploy first", "code": "swarm_update_unfinished",
		})
		return true
	}
	if svc.Mode != "replicated" {
		writeJSON(w, http.StatusConflict, map[string]string{
			"error": "service " + service + " runs in " + svc.Mode + " mode; only replicated services are scaled", "code": "swarm_not_replicated",
		})
		return true
	}
	if req.Replicas > 1 && !req.Force {
		if img, stateful := compose.StatefulImage(file.Spec.TaskTemplate.ContainerSpec.Image); stateful && len(file.Spec.TaskTemplate.ContainerSpec.Mounts) > 0 {
			writeJSON(w, http.StatusConflict, map[string]any{
				"warning":      "stateful_service",
				"message":      "Service " + service + " looks like a database (" + img + ") with mounted volumes. Scaling may cause data corruption.",
				"force_needed": true,
			})
			return true
		}
	}
	managers, err := h.Clusters.WriteHosts(r.Context(), clusterID)
	if err != nil {
		writeSwarmWriteError(w, err)
		return true
	}
	out := swarmScaleResponse{ClusterID: clusterID}
	if file.Spec.Mode.Replicated != nil {
		out.FileReplicas = file.Spec.Mode.Replicated.Replicas
	}
	prev := 0
	if svc.Replicas != nil && *svc.Replicas <= math.MaxInt32 {
		prev = int(*svc.Replicas)
	}
	wctx := context.WithoutCancel(r.Context())
	target := &scaling.ClusterTarget{ClusterID: clusterID, Stack: name, Service: service,
		Apply: func(ctx context.Context, replicas int) (int, error) {
			var err error
			out.Manager, err = h.writeSwarmScale(ctx, managers, name, full, svc.ID, uint64(max(replicas, 0)), stacklock.OpScale)
			return prev, err
		}}
	result, err := target.Scale(wctx, "", "", req.Replicas)
	if err == nil || errors.Is(err, host.ErrSwarmWriteUnknown) {
		n := uint64(req.Replicas)
		if serr := h.Deployments.SetSwarmReplicas(wctx, name, clusterID, full, n); serr != nil {
			slog.Warn("record swarm replicas", "stack", name, "service", full, "err", serr)
		}
		h.forgetSwarmChanges(name)
	}
	if err != nil {
		h.auditDetached(r, audit.ActionStackDeploy, name, map[string]any{
			"action": "scale", "service": service, "replicas": req.Replicas, "cluster": clusterID, "manager": out.Manager, "error": err.Error(),
		})
		if writeStackBusy(w, err) {
			return true
		}
		if errors.Is(err, host.ErrSwarmWriteUnknown) {
			writeError(w, http.StatusBadGateway, err.Error())
			return true
		}
		writeSwarmWriteError(w, err)
		return true
	}
	out.ScaleResult = *result
	h.auditDetached(r, audit.ActionStackDeploy, name, map[string]any{
		"action": "scale", "service": service, "previous": result.Previous, "current": result.Current,
		"cluster": clusterID, "manager": out.Manager,
	})
	writeJSON(w, http.StatusOK, out)
	return true
}

// writeSwarmScale sends a scale of service id to the first manager that
// takes it and returns that manager. A manager whose host lock is busy or
// that never got the write is skipped.
func (h *Handlers) writeSwarmScale(ctx context.Context, managers []string, stack, full, id string, n uint64, op string) (string, error) {
	areq := agents.SwarmServiceActionReq{Stack: stack, Service: full, ID: id, Action: agents.SwarmServiceScale, Replicas: &n}
	var err error
	manager := ""
	for _, m := range managers {
		hostRelease, lerr := h.StackLocks.TryLock(stacklock.HostKey(m, stack), op)
		if lerr != nil {
			err = lerr
			continue
		}
		manager = m
		var res agents.SwarmWriteResult
		res, err = h.swarmService().SwarmServiceAction(ctx, m, areq)
		hostRelease()
		if err == nil && res.Action != agents.SwarmActionUpdated {
			err = errors.New(res.Error)
		}
		if !writeNotSent(err) {
			break
		}
	}
	return manager, err
}
