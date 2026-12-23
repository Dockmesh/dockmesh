package handlers

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/clusters"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/stacklock"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

// swarmStackRemoval is what deleting a stack removes from its cluster. Kept
// are the stack's other services and networks; volumes always stay.
type swarmStackRemoval struct {
	ClusterID string `json:"cluster_id"`
	swarmPrune
	// Secrets and Configs are the ones Dockmesh created for the stack.
	Secrets []string `json:"secrets"`
	Configs []string `json:"configs"`
	Kept    []string `json:"kept"`
	// ClusterRemoved: the cluster is no longer in Dockmesh, so nothing on
	// it is touched.
	ClusterRemoved bool `json:"cluster_removed,omitempty"`
}

// stackCluster is the cluster stack name is deployed to, "" without one. It
// answers the request itself when the caller may not delete the stack there.
func (h *Handlers) stackCluster(w http.ResponseWriter, r *http.Request, name string) (id string, ok bool) {
	if h.Deployments == nil {
		return "", true
	}
	d, err := h.Deployments.Get(r.Context(), name)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "load stack deployment failed")
		return "", false
	}
	if d == nil || d.TargetKind != stacks.TargetCluster {
		return "", true
	}
	if h.Clusters == nil || h.Hosts == nil && h.SwarmOps == nil {
		writeError(w, http.StatusServiceUnavailable, "clusters are not available")
		return "", false
	}
	res := h.stackTargetReq(stacks.Target{Kind: stacks.TargetCluster, ID: d.TargetID}, name)
	if !h.allowedOn(r, res) {
		h.writeScopeDenied(w, r, rbac.PermStacksDelete, res, "stack "+name)
		return "", false
	}
	return d.TargetID, true
}

// previewClusterDelete lists what deleteFromCluster would remove.
func (h *Handlers) previewClusterDelete(w http.ResponseWriter, r *http.Request, name, clusterID string) {
	managers, err := h.Clusters.WriteHosts(r.Context(), clusterID)
	if errors.Is(err, clusters.ErrNotFound) {
		writeJSON(w, http.StatusOK, swarmStackRemoval{ClusterID: clusterID, swarmPrune: emptyPrune(), Secrets: []string{}, Configs: []string{}, Kept: []string{}, ClusterRemoved: true})
		return
	}
	if err != nil {
		writeSwarmWriteError(w, err)
		return
	}
	out := swarmStackRemoval{ClusterID: clusterID}
	for _, m := range managers {
		if out.swarmPrune, out.Kept, err = h.clusterStackObjects(r.Context(), m, name); err != nil {
			continue
		}
		var used []string
		if out.Secrets, out.Configs, used, err = h.stackObjectNames(r.Context(), m, name); err == nil {
			out.Kept = append(out.Kept, used...)
			writeJSON(w, http.StatusOK, out)
			return
		}
	}
	slog.Info("cluster stack delete: preview", "stack", name, "err", err)
	writeError(w, http.StatusServiceUnavailable, "the stack's cluster can't be read now; delete the stack once it can")
}

// deleteFromCluster removes the services Dockmesh manages and the networks it
// created for the stack through a verified manager, then the stack itself. Unless every
// one of them is gone the stack stays, so the delete can be repeated. The
// caller holds the stack's target lock.
func (h *Handlers) deleteFromCluster(w http.ResponseWriter, r *http.Request, name, clusterID string) {
	// A delete also resolves a stuck rollout, so it ends the hold on it.
	release, ended, err := h.endSwarmHold(clusterID, name, stacklock.OpDelete)
	if err != nil {
		writeStackBusy(w, err)
		return
	}
	deleted := false
	defer func(ctx context.Context) {
		if ended != nil && !deleted {
			h.holdWhileRollingOutThen(ctx, clusterID, name, release, ended.settled)
		} else {
			release()
		}
	}(r.Context())
	if h.refuseMigrating(w, r, name) {
		return
	}

	wctx := context.WithoutCancel(r.Context())
	out := swarmStackRemoval{ClusterID: clusterID, swarmPrune: emptyPrune(), Secrets: []string{}, Configs: []string{}, Kept: []string{}}
	manager := ""
	managers, err := h.Clusters.WriteHosts(r.Context(), clusterID)
	if errors.Is(err, clusters.ErrNotFound) {
		out.ClusterRemoved, err = true, nil
	}
	if err != nil {
		writeSwarmWriteError(w, err)
		return
	}
	for _, m := range managers {
		var hostRelease func()
		if hostRelease, err = h.StackLocks.TryLock(stacklock.HostKey(m, name), stacklock.OpDelete); err != nil {
			continue
		}
		manager = m
		if out.swarmPrune, out.Kept, err = h.clusterStackObjects(wctx, m, name); err != nil {
			hostRelease()
			continue
		}
		var used []string
		if out.Secrets, out.Configs, used, err = h.stackObjectNames(wctx, m, name); err != nil {
			hostRelease()
			continue
		}
		out.Kept = append(out.Kept, used...)
		if out.empty() && len(out.Secrets) == 0 && len(out.Configs) == 0 {
			hostRelease()
			break
		}
		var res agents.SwarmRemoveResp
		res, err = h.swarm().SwarmRemove(wctx, m, agents.SwarmRemoveReq{
			Stack: name, Services: out.Services, Networks: out.Networks, Secrets: out.Secrets, Configs: out.Configs,
		})
		if err == nil && h.swarm().SwarmTakesStackObjects(m) {
			h.collectStackObjects(wctx, r, clusterID, name, m, "stack delete", used)
		}
		hostRelease()
		if writeNotSent(err) {
			continue
		}
		if err != nil {
			res = objectsNotRemoved(notRemoved(out.swarmPrune, err), out.Secrets, out.Configs, err)
		}
		h.auditSwarmRemoves(r, name, clusterID, m, res)
		h.auditObjectRemoves(r, name, clusterID, m, "stack delete", res.Secrets, res.Configs)
		if msg := removeError(res); msg != "" && !errors.Is(err, agents.ErrSwarmWriteRefused) {
			writeError(w, http.StatusBadGateway, "not everything could be removed from the cluster, so the stack was kept; delete it again. "+msg)
			return
		}
		break
	}
	if err != nil {
		slog.Info("cluster stack delete", "stack", name, "manager", manager, "err", err)
		switch {
		case writeStackBusy(w, err):
		case errors.Is(err, errPruneUnknown):
			writeError(w, http.StatusServiceUnavailable, "the stack's cluster can't be read now; delete the stack once it can")
		default:
			writeSwarmWriteError(w, err)
		}
		return
	}
	if err := h.finishStackDelete(wctx, name, true); err != nil {
		writeStackError(w, err)
		return
	}
	deleted = true
	h.forgetSwarmChanges(name)
	h.auditDetached(r, audit.ActionStackDelete, name, map[string]any{
		"cluster": clusterID, "manager": manager, "services_removed": out.Services, "networks_removed": out.Networks,
		"secrets_removed": out.Secrets, "configs_removed": out.Configs,
		"kept": out.Kept, "cluster_removed": out.ClusterRemoved,
	})
	writeJSON(w, http.StatusOK, out)
}

// clusterStackObjects is everything of the stack on its cluster. An agent
// too old to report which objects are Dockmesh's can't tell that none are.
func (h *Handlers) clusterStackObjects(ctx context.Context, manager, stack string) (own swarmPrune, others []string, err error) {
	own, others, err = h.stackLeftovers(ctx, manager, agents.SwarmDeployReq{Stack: stack})
	if err == nil && own.empty() && len(others) > 0 && !h.swarm().SwarmTakesContainerOptions(manager) {
		err = host.ErrAgentNoContainerOptions
	}
	return own, others, err
}

func emptyPrune() swarmPrune { return swarmPrune{Services: []string{}, Networks: []string{}} }

// notRemoved is the outcome of a remove that failed with err as a whole.
func notRemoved(p swarmPrune, err error) agents.SwarmRemoveResp {
	action := agents.SwarmActionFailed
	if errors.Is(err, host.ErrSwarmWriteUnknown) {
		action = agents.SwarmActionUnknown
	}
	var res agents.SwarmRemoveResp
	for _, n := range p.Services {
		res.Services = append(res.Services, agents.SwarmWriteResult{Name: n, Action: action, Error: err.Error()})
	}
	for _, n := range p.Networks {
		res.Networks = append(res.Networks, agents.SwarmWriteResult{Name: n, Action: action, Error: err.Error()})
	}
	return res
}

// objectsNotRemoved adds the secrets and configs of a delete that failed
// as a whole to res.
func objectsNotRemoved(res agents.SwarmRemoveResp, secrets, configs []string, err error) agents.SwarmRemoveResp {
	action := agents.SwarmActionFailed
	if errors.Is(err, host.ErrSwarmWriteUnknown) {
		action = agents.SwarmActionUnknown
	}
	for _, n := range secrets {
		res.Secrets = append(res.Secrets, agents.SwarmWriteResult{Name: n, Action: action, Error: err.Error()})
	}
	for _, n := range configs {
		res.Configs = append(res.Configs, agents.SwarmWriteResult{Name: n, Action: action, Error: err.Error()})
	}
	return res
}

// removeError names the first object a remove left or may have left.
func removeError(res agents.SwarmRemoveResp) string {
	for _, x := range slices.Concat(res.Services, res.Networks, res.Secrets, res.Configs) {
		if x.Action == agents.SwarmActionFailed || x.Action == agents.SwarmActionUnknown {
			return x.Name + ": " + x.Error
		}
	}
	return ""
}
