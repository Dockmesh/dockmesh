package handlers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/dockmesh/dockmesh/internal/backup"
	"github.com/dockmesh/dockmesh/internal/clusters"
	"github.com/dockmesh/dockmesh/internal/docker"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

// checkClusterJobPlacement validates a cluster job's source: the cluster
// must exist, a stack must be deployed on it, and a volume must exist on
// one of its nodes. Call it after the scope checks.
func (h *Handlers) checkClusterJobPlacement(w http.ResponseWriter, r *http.Request, in backup.JobInput) bool {
	if msg, status := h.clusterSourceProblem(r, in); msg != "" {
		writeError(w, status, msg)
		return false
	}
	if len(in.Sources) != 1 || in.Sources[0].Type != "volume" {
		return true
	}
	plan, err := h.planCluster(r.Context(), in)
	if err != nil {
		slog.Info("backup job cluster volume check", "cluster", in.ClusterID, "err", err)
		writeError(w, http.StatusBadRequest, fmt.Sprintf("can't check volume %s on cluster %s: %s", in.Sources[0].Name, in.ClusterID, err))
		return false
	}
	for _, b := range plan.Blockers {
		if b.Code == backup.BlockVolumeMissing {
			writeError(w, http.StatusBadRequest, b.Message)
			return false
		}
	}
	return true
}

// clusterSourceProblem explains why in's source can't be backed up on its
// cluster, with the status to answer, or returns "". Stacks the caller
// can't see on their target get the same answer as missing ones.
func (h *Handlers) clusterSourceProblem(r *http.Request, in backup.JobInput) (string, int) {
	if h.Clusters == nil {
		return "clusters are not available", http.StatusServiceUnavailable
	}
	if len(in.Sources) != 1 {
		return "a cluster job backs up exactly one stack or volume", http.StatusBadRequest
	}
	if _, err := h.Clusters.Get(r.Context(), in.ClusterID); errors.Is(err, clusters.ErrNotFound) {
		return "unknown cluster " + in.ClusterID, http.StatusBadRequest
	} else if err != nil {
		return err.Error(), http.StatusInternalServerError
	}
	src := in.Sources[0]
	switch src.Type {
	case "stack":
		notHere := "stack " + src.Name + " is not deployed on cluster " + in.ClusterID
		if h.Stacks != nil {
			if _, err := h.Stacks.Get(src.Name); err != nil && !errors.Is(err, stacks.ErrLinkHeld) {
				return notHere, http.StatusBadRequest
			}
		}
		if h.Deployments == nil {
			return "", 0
		}
		dep, err := h.Deployments.Get(r.Context(), src.Name)
		switch {
		case err != nil:
			slog.Warn("backup job stack deployment", "stack", src.Name, "err", err)
			return notHere, http.StatusBadRequest
		case dep != nil && dep.TargetKind == stacks.TargetCluster && dep.TargetID == in.ClusterID:
			return "", 0
		case dep != nil && dep.TargetKind == stacks.TargetCluster:
			if h.allowedOn(r, rbac.Resource{ClusterID: dep.TargetID, StackName: src.Name}) {
				return fmt.Sprintf("stack %s runs on cluster %s; its backup job has to run there", src.Name, dep.TargetID), http.StatusBadRequest
			}
		case dep != nil && dep.HostID != "":
			if h.allowedOn(r, h.stackScopeReq(dep.HostID, src.Name)) {
				return fmt.Sprintf("stack %s is deployed on host %s; create its backup job on that host", src.Name, dep.HostID), http.StatusBadRequest
			}
		}
		return notHere, http.StatusBadRequest
	case "volume":
		if err := docker.CheckVolumeName(src.Name); err != nil {
			return "volume source must be a Docker volume name: " + err.Error(), http.StatusBadRequest
		}
		return "", 0
	case "system":
		return "system backups run on the server host only", http.StatusBadRequest
	default:
		return "unknown source type " + src.Type, http.StatusBadRequest
	}
}

// PreviewBackupJob answers where the volumes of a cluster job's source
// live right now: per volume its class and the copies a run would read,
// with warnings and what would fail the run. It needs backups.view on the
// cluster (and the stack, for a stack source).
//
//	POST /api/v1/backups/preview
func (h *Handlers) PreviewBackupJob(w http.ResponseWriter, r *http.Request) {
	if h.Backups == nil {
		writeError(w, http.StatusServiceUnavailable, "backups not configured")
		return
	}
	var in backup.JobInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	if in.ClusterID == "" {
		writeError(w, http.StatusBadRequest, "cluster_id required: the preview is for cluster jobs")
		return
	}
	if !h.requireClusterJobScope(w, r, in.ClusterID, in.Sources) || !h.requireSourcesNotOwn(w, r, h.newOwnVolumeCheck(), "", in.ClusterID, in.Sources) {
		return
	}
	if msg, status := h.clusterSourceProblem(r, in); msg != "" {
		writeError(w, status, msg)
		return
	}
	plan, err := h.planCluster(r.Context(), in)
	if err != nil {
		writeClusterReadError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, plan)
}

func (h *Handlers) planCluster(ctx context.Context, in backup.JobInput) (*backup.ClusterPlan, error) {
	if h.clusterPlan != nil {
		return h.clusterPlan(ctx, in)
	}
	return h.Backups.PreviewCluster(ctx, in)
}
