package handlers

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/backup"
	"github.com/dockmesh/dockmesh/internal/docker"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/operations"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/spool"
	"github.com/dockmesh/dockmesh/internal/stacklock"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

type clusterRestorePlanRequest struct {
	TargetStack string                       `json:"target_stack"`
	Volumes     []backup.ClusterVolumeChoice `json:"volumes"`
}

// PlanClusterRestore answers which copy of each volume of a cluster run
// would be restored to which node, with the defaults for choices left
// empty, the services that keep a volume busy and placement warnings.
// Nothing is written.
//
//	POST /api/v1/backups/runs/{id}/restore-plan
func (h *Handlers) PlanClusterRestore(w http.ResponseWriter, r *http.Request) {
	if h.Backups == nil {
		writeError(w, http.StatusServiceUnavailable, "backups not configured")
		return
	}
	run, ok := h.runForAccess(w, r, rbac.PermBackupsRestore)
	if !ok {
		return
	}
	if run.ClusterID == "" {
		writeError(w, http.StatusBadRequest, "run is not a backup of a Swarm cluster")
		return
	}
	var req clusterRestorePlanRequest
	if r.ContentLength != 0 {
		if err := decodeJSON(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid body")
			return
		}
	}
	target, ok := clusterRestoreTarget(w, run, req.TargetStack, "")
	if !ok {
		return
	}
	if run.Sources[0].Type == "stack" && !h.requireClusterStackRestoreTarget(w, r, run.ClusterID, target) {
		return
	}
	plan, err := h.Backups.ClusterRestorePlan(r.Context(), run.ID, target, req.Volumes)
	switch {
	case errors.Is(err, backup.ErrRestoreChoice):
		writeError(w, http.StatusBadRequest, err.Error())
		return
	case errors.Is(err, backup.ErrNotRestorable):
		writeError(w, http.StatusConflict, err.Error())
		return
	case err != nil:
		writeClusterReadError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, plan)
}

// clusterRestoreTarget is the stack (stack runs) or volume a cluster run
// is restored into; volumes of cluster runs keep their name.
func clusterRestoreTarget(w http.ResponseWriter, run *backup.Run, targetStack, destVolume string) (string, bool) {
	if len(run.Sources) == 0 {
		writeError(w, http.StatusBadRequest, "run has no sources")
		return "", false
	}
	src := run.Sources[0]
	switch src.Type {
	case "stack":
		target := targetStack
		if target == "" {
			target = destVolume
		}
		if target == "" {
			target = src.Name
		}
		if err := stacks.ValidateName(target); err != nil {
			writeError(w, http.StatusBadRequest, "invalid stack name: "+err.Error())
			return "", false
		}
		return target, true
	case "volume":
		if destVolume != "" && destVolume != src.Name {
			writeError(w, http.StatusBadRequest, "a volume of a cluster backup is restored under its own name; pick the node instead")
			return "", false
		}
		return src.Name, true
	}
	writeError(w, http.StatusBadRequest, "cannot restore a "+src.Type+" backup into a volume or stack")
	return "", false
}

// restoreClusterRun restores a run of a cluster job: each volume's copy
// to the node picked in req.Volumes (or the default), stack files to the
// server. It needs backups.restore on the cluster (checked by
// runForAccess) and, for stack files, the stack permission on the
// cluster.
func (h *Handlers) restoreClusterRun(w http.ResponseWriter, r *http.Request, run *backup.Run, kind string, req restoreRequest, stackOnly bool) {
	if stackOnly && kind != "stack" {
		writeError(w, http.StatusBadRequest, "run is not a stack backup")
		return
	}
	if req.HostID != "" {
		writeError(w, http.StatusBadRequest, "host_id does not apply to a Swarm cluster backup; pick the node per volume in volumes")
		return
	}
	target, ok := clusterRestoreTarget(w, run, req.TargetStack, req.DestVolume)
	if !ok {
		return
	}
	if kind == "stack" && !h.requireClusterStackRestoreTarget(w, r, run.ClusterID, target) {
		return
	}
	if source := run.Sources[0].Name; target != source && !h.requireSourceEnv(w, r, source, rbac.Resource{ClusterID: run.ClusterID, StackName: source}) {
		return
	}
	opts := backup.RestoreOptions{
		Target: target, Replace: req.Mode == "replace", AcceptUnverified: req.AcceptUnverified, Cluster: req.Volumes,
		LockStack: func(clusterID, stack string) (func(), error) {
			if h.StackLocks == nil {
				return func() {}, nil
			}
			return h.StackLocks.TryLock(stacklock.ClusterKey(clusterID, stack), stacklock.OpRestore)
		},
	}
	if !h.callerIsAdmin(r) {
		opts.CheckVolume = h.newOwnVolumeCheck().checkRestore
	}
	if run.Restorable() && run.Unverified() && !opts.Replace && !opts.AcceptUnverified {
		writeUnverified(w)
		return
	}
	op := h.Operations.Start(r.Context(), operations.Spec{
		Kind:   opBackupRestore,
		Target: target,
		Ref:    operations.BackupRunRef(run.ID),
		Actor:  opActor(r.Context()),
		Steps:  backup.RestoreSteps,
	})
	if kind == "stack" {
		op.AddSecrets(h.stackEnvValues(target)...)
	}
	report, err := h.Backups.Restore(operations.WithOp(context.WithoutCancel(r.Context()), op), run.ID, opts)
	op.Finish(err)
	if h.writeClusterRestoreError(w, r, run, err) {
		return
	}
	volumes := make([]string, 0, len(report.Copies))
	for _, c := range report.Copies {
		v := c.Volume + "@" + c.NodeName
		if c.From != "" {
			v += " from " + c.From
		}
		volumes = append(volumes, v)
	}
	h.audit(r, audit.ActionBackupRestore, operations.BackupRunRef(run.ID), map[string]any{
		"kind": report.Kind, "target": target, "cluster_id": run.ClusterID, "mode": report.Mode,
		"checksum": checksumState(run), "volumes": volumes,
	})
	writeJSON(w, http.StatusOK, report)
}

// writeClusterRestoreError answers a failed cluster restore and reports
// whether there was an error.
func (h *Handlers) writeClusterRestoreError(w http.ResponseWriter, r *http.Request, run *backup.Run, err error) bool {
	var inUse *backup.ServiceInUseError
	var volInUse *backup.VolumeInUseError
	switch {
	case err == nil:
		return false
	case h.writeArchiveMissing(w, r, run, err):
	case writeStackBusy(w, err):
	case errors.As(err, &inUse):
		body := map[string]any{"error": err.Error(), "code": "volume_in_use", "volume": inUse.Volume, "services": inUse.Services}
		if inUse.Stack != "" {
			body["stack"] = inUse.Stack
			body["link"] = "/stacks/" + url.PathEscape(inUse.Stack) + "?scale=" + url.QueryEscape(strings.TrimPrefix(inUse.Services[0], inUse.Stack+"_"))
		}
		writeJSON(w, http.StatusConflict, body)
	case errors.Is(err, errOwnVolume):
		h.denyPerm(w, r, rbac.PermSystemUpdate, err.Error())
	case errors.Is(err, backup.ErrRestoreChoice), errors.Is(err, docker.ErrInvalidVolumeName):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, spool.ErrNoSpace):
		writeError(w, http.StatusInsufficientStorage, err.Error())
	case errors.Is(err, backup.ErrNotRestorable), errors.Is(err, backup.ErrRestoreBusy),
		errors.Is(err, backup.ErrUnverifiedReplace), errors.Is(err, host.ErrAgentTooOld), errors.As(err, &volInUse),
		errors.Is(err, operations.ErrCancelled):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, backup.ErrArchiveInvalid), errors.Is(err, backup.ErrArchiveMismatch):
		writeError(w, http.StatusUnprocessableEntity, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, err.Error())
	}
	return true
}

// requireClusterStackRestoreTarget guards writing a stack's files from a
// cluster backup: it needs stacks.update (or stacks.create for a new
// stack) on the cluster, and the stack must be on that cluster or have no
// target; an existing stack without a target also needs its own scope.
func (h *Handlers) requireClusterStackRestoreTarget(w http.ResponseWriter, r *http.Request, clusterID, stack string) bool {
	perm := rbac.PermStacksCreate
	if h.Stacks != nil {
		// A directory without compose.yaml still holds another stack's
		// files, so it counts as existing.
		if h.Stacks.DirExists(stack) {
			perm = rbac.PermStacksUpdate
		}
	}
	if !middleware.Allowed(r.Context(), perm) {
		h.denyPerm(w, r, perm, "restoring stack "+stack+" needs the "+string(perm)+" permission")
		return false
	}
	res := rbac.Resource{ClusterID: clusterID, StackName: stack}
	if !h.allowedOn(r, res, perm) {
		h.writeScopeDenied(w, r, perm, res, "stack "+stack)
		return false
	}
	if h.Deployments == nil {
		return true
	}
	target, err := h.Deployments.TargetOf(r.Context(), stack)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return false
	}
	switch {
	case target.Kind == stacks.TargetCluster && target.ID == clusterID:
		return true
	case target.ID != "":
		writeError(w, http.StatusConflict, "stack "+stack+" is deployed elsewhere; restore the backup as another stack name")
		return false
	case perm == rbac.PermStacksUpdate:
		// An existing stack without a target belongs to no cluster, so a
		// cluster scope does not reach it.
		if res := h.stackScopeReq("", stack); !h.allowedOn(r, res, perm) {
			h.writeScopeDenied(w, r, perm, res, "stack "+stack)
			return false
		}
	}
	return true
}
