package handlers

import (
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"

	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/deploy"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/stacklock"
	"github.com/dockmesh/dockmesh/internal/stacks"
	"github.com/go-chi/chi/v5"
)

// ListDeployHistory returns the saved deploy snapshots for a stack,
// newest first. Compose YAML is NOT included — lightweight for the
// initial render; callers open a specific entry to see the YAML diff.
//
//	GET /api/v1/stacks/{name}/deployments
//
// P.12.6.
func (h *Handlers) ListDeployHistory(w http.ResponseWriter, r *http.Request) {
	if h.DeployHistory == nil {
		writeError(w, http.StatusServiceUnavailable, "deploy history store not configured")
		return
	}
	name := chi.URLParam(r, "name")
	limit := 50
	if q := r.URL.Query().Get("limit"); q != "" {
		if n, err := strconv.Atoi(q); err == nil && n > 0 {
			limit = n
		}
	}
	entries, err := h.DeployHistory.List(r.Context(), name, limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, entries)
}

// GetDeployHistoryEntry returns a single past deploy with its full
// compose YAML and the resolved services list. Used by the UI to let
// the operator confirm the target before rolling back.
//
//	GET /api/v1/stacks/{name}/deployments/{id}
func (h *Handlers) GetDeployHistoryEntry(w http.ResponseWriter, r *http.Request) {
	if h.DeployHistory == nil {
		writeError(w, http.StatusServiceUnavailable, "deploy history store not configured")
		return
	}
	name := chi.URLParam(r, "name")
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}
	entry, err := h.DeployHistory.Get(r.Context(), name, id)
	if err != nil {
		if errors.Is(err, stacks.ErrHistoryNotFound) {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, entry)
}

// RollbackToDeployment overwrites the stack's compose.yaml with the
// compose snapshot from the given history row and re-runs Deploy.
// Env is deliberately kept as-is so current secrets aren't clobbered.
//
//	POST /api/v1/stacks/{name}/deployments/{id}/rollback
//
// The rollback itself creates a fresh history row so operators can see
// "rolled back to v12" in the list and, if the rollback causes a new
// problem, roll forward again. P.12.6.
func (h *Handlers) RollbackToDeployment(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	if h.DeployHistory == nil {
		writeError(w, http.StatusServiceUnavailable, "deploy history store not configured")
		return
	}
	targetRelease, err := h.StackLocks.TryLock(stacklock.TargetKey(name), stacklock.OpDeploy)
	if err != nil {
		writeStackBusy(w, err)
		return
	}
	defer targetRelease()
	target, err := h.pickStackHost(r, name)
	if err != nil {
		writeStackTargetError(w, err)
		return
	}
	if h.refuseOtherHost(w, r, name, target) {
		return
	}
	if !h.requireHostAccess(w, r, target.ID()) {
		return
	}
	scopeReq := h.stackScopeReq(target.ID(), name)
	if !h.allowedOn(r, scopeReq) {
		h.writeScopeDenied(w, r, rbac.PermStacksDeploy, scopeReq, "stack "+name)
		return
	}
	if h.refuseOwnProject(w, r, target.ID(), name) {
		return
	}
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}

	entry, err := h.DeployHistory.Get(r.Context(), name, id)
	if err != nil {
		if errors.Is(err, stacks.ErrHistoryNotFound) {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	if entry.ComposeYAML == "" {
		writeError(w, http.StatusUnprocessableEntity, "this deploy's compose snapshot was removed because it contained .env values; roll back to another deploy")
		return
	}
	release, ok := h.lockStack(w, r, target.ID(), name, stacklock.OpDeploy)
	if !ok {
		return
	}
	defer release()
	if h.refuseMigrating(w, r, name) {
		return
	}
	// A current file over the limit must not block going back to a version
	// within it.
	snap, err := h.hostSnapshot(host.WithEngine(r.Context(), target), name)
	if err != nil && !errors.Is(err, compose.ErrFileLimit) {
		writeStackError(w, err)
		return
	}
	// Keep the checked env so rollback only swings compose.yaml — secrets stay put.
	current := snap.Detail
	dir, err := h.Stacks.Dir(name)
	if err != nil {
		writeStackError(w, err)
		return
	}
	if entry.Environment != "" {
		available, err := compose.DiscoverEnvironments(dir)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if !slices.Contains(available, entry.Environment) {
			writeError(w, http.StatusUnprocessableEntity, "this deploy used the environment override "+
				entry.Environment+", but compose."+entry.Environment+".yaml no longer exists")
			return
		}
	}

	mergedEnv, err := h.mergeGlobalEnv(r.Context(), current.Env)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	// The files the rollback target reads may differ from those of the
	// current compose.yaml; they are listed with the others, so a
	// confirmation covers only what was shown.
	var overlay []byte
	if entry.Environment != "" {
		if overlay, err = h.Stacks.OverrideContent(snap, entry.Environment); err != nil {
			writeStackError(w, err)
			return
		}
	}
	if err := deploy.AddReferencedFiles(host.WithEngine(r.Context(), target), h.globalVars(), h.Stacks, snap, []byte(entry.ComposeYAML), entry.Environment, overlay); err != nil {
		writeStackError(w, err)
		return
	}
	if !h.checkChanged(w, r, snap) {
		return
	}

	// The merge reads only the checked bytes, so the text checked here is
	// the one deployed.
	deployYAML := entry.ComposeYAML
	if entry.Environment != "" {
		ctx := deploy.WithSnapshotFiles(host.WithEngine(r.Context(), target), snap)
		if deployYAML, err = compose.MergeEnvironmentContent(ctx, dir, name, mergedEnv, entry.Environment,
			[]byte(entry.ComposeYAML), overlay, host.ResolvesStackPaths(target)); err != nil {
			writeError(w, http.StatusUnprocessableEntity, "apply environment override "+entry.Environment+": "+err.Error())
			return
		}
	}
	if h.refuseOwnMountsDeploy(w, r.WithContext(deploy.WithSnapshotFiles(r.Context(), snap)), target, name, deployYAML, mergedEnv) {
		return
	}
	nowApplied, ok := h.confirmNowApplied(w, r.WithContext(deploy.WithSnapshotFiles(r.Context(), snap)), target, name, deployYAML, mergedEnv)
	if !ok {
		return
	}
	if !h.confirmStack(w, r, snap) {
		return
	}
	if _, err := h.Stacks.Update(name, entry.ComposeYAML, current.Env); err != nil {
		writeError(w, http.StatusInternalServerError, "update stack files: "+err.Error())
		return
	}

	h.clearGitPending(r.Context(), name)
	res, err := target.DeployStack(deploy.WithSnapshotFiles(r.Context(), snap), name, deployYAML, mergedEnv)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "redeploy failed: "+err.Error()+
			". The stack's compose.yaml has already been overwritten with the rollback target; inspect the stack and either retry or roll forward.")
		return
	}
	if h.Deployments != nil {
		if err := h.Deployments.Set(r.Context(), name, target.ID(), "deployed"); err != nil {
			slog.Warn("set stack deployment after rollback", "stack", name, "err", err)
		}
	}

	// Record the rollback itself as a new history row so the list
	// shows "rolled back to #N" as a first-class event. Uses the
	// per-stack version counter so the note matches what the UI
	// shows in the timeline (#1, #2, …) rather than the global DB id.
	note := "rollback to #" + strconv.Itoa(entry.Version)
	services := make([]stacks.DeployHistoryService, 0, len(res.Services))
	for _, s := range res.Services {
		services = append(services, stacks.DeployHistoryService{Service: s.Name, Image: s.Image})
	}
	if _, err := h.DeployHistory.RecordEnvironment(r.Context(), name, target.ID(), entry.ComposeYAML, entry.Environment, note, middleware.UserID(r.Context()), services); err != nil {
		slog.Warn("record rollback history", "stack", name, "err", err)
	}

	h.audit(r, audit.ActionStackDeploy, name, map[string]any{
		"action":         "rollback",
		"rollback_to_id": entry.ID,
		"host":           target.ID(),
		"now_applied":    nowAppliedKeys(nowApplied),
	})
	slog.Info("rollback",
		"stack", name, "target_id", entry.ID, "host", target.ID())
	writeJSON(w, http.StatusOK, map[string]any{
		"rolled_back_to":   entry.ID,
		"deployed_at_orig": entry.DeployedAt,
		"result":           res,
	})
}
