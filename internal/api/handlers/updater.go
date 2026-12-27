package handlers

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/deploy"
	"github.com/dockmesh/dockmesh/internal/operations"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/stacks"
	"github.com/dockmesh/dockmesh/internal/swarmtask"
	"github.com/dockmesh/dockmesh/internal/updater"
	"github.com/go-chi/chi/v5"
)

type rollbackRequest struct {
	HistoryID int64 `json:"history_id"`
}

func (h *Handlers) UpdateContainer(w http.ResponseWriter, r *http.Request) {
	if h.Updater == nil {
		writeError(w, http.StatusServiceUnavailable, "updater not configured")
		return
	}
	id := chi.URLParam(r, "id")
	if !h.requireContainerScope(w, r, rbac.PermContainersUpgrade, "local", id) {
		return
	}
	if h.writeIfSwarmTask(w, r, id) {
		return
	}
	r, ok := h.allowStackRebuild(w, r, id)
	if !ok {
		return
	}
	// Detached from the request: closing the tab mid-update must not cancel
	// the pull or interrupt the container swap. A user can cancel the pull
	// through the operation.
	ctx := context.WithoutCancel(r.Context())
	dr := r.WithContext(ctx)
	op := h.startImageUpdateOp(dr, id, "", false)
	res, err := h.Updater.Update(operations.WithOp(ctx, op), id, middleware.UserID(ctx))
	op.Finish(err)
	if svc, ok := swarmtask.AsManaged(err); ok {
		writeSwarmManaged(w, svc)
		return
	}
	if writeMigrationConflict(w, err) {
		return
	}
	if errors.Is(err, updater.ErrOwnVolume) {
		h.denyPerm(w, r, rbac.PermSystemUpdate, err.Error())
		return
	}
	if errors.Is(err, updater.ErrBusy) || errors.Is(err, updater.ErrNoHost) || errors.Is(err, operations.ErrCancelled) || errors.Is(err, stacks.ErrModifiedOutside) || errors.Is(err, stacks.ErrLinkHeld) ||
		errors.Is(err, compose.ErrDependencyNotReady) {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	if errors.Is(err, compose.ErrFileLimit) {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if res.Updated {
		h.UpdateWatcher.MarkUpdated(ctx, "local", res.Image) //nolint:contextcheck // ctx is the request context without its cancellation
		h.audit(dr, audit.ActionContainerUpdate, res.ContainerName, map[string]string{
			"image":    res.Image,
			"from":     trim(res.OldDigest),
			"to":       trim(res.NewDigest),
			"rollback": res.RollbackTag,
		})
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *Handlers) RollbackContainer(w http.ResponseWriter, r *http.Request) {
	if h.Updater == nil {
		writeError(w, http.StatusServiceUnavailable, "updater not configured")
		return
	}
	id := chi.URLParam(r, "id")
	if !h.requireContainerScope(w, r, rbac.PermContainersUpgrade, "local", id) {
		return
	}
	var req rollbackRequest
	if err := decodeJSON(r, &req); err != nil || req.HistoryID == 0 {
		writeError(w, http.StatusBadRequest, "history_id required")
		return
	}
	if h.writeIfSwarmTask(w, r, id) {
		return
	}
	r, ok := h.allowStackRebuild(w, r, id)
	if !ok {
		return
	}
	res, err := h.Updater.Rollback(r.Context(), id, req.HistoryID, middleware.UserID(r.Context()))
	if svc, ok := swarmtask.AsManaged(err); ok {
		writeSwarmManaged(w, svc)
		return
	}
	if writeMigrationConflict(w, err) {
		return
	}
	if errors.Is(err, updater.ErrOwnVolume) {
		h.denyPerm(w, r, rbac.PermSystemUpdate, err.Error())
		return
	}
	if errors.Is(err, updater.ErrHistoryNotFound) {
		writeError(w, http.StatusNotFound, "history entry not found")
		return
	}
	if errors.Is(err, updater.ErrAlreadyRolledBack) {
		writeError(w, http.StatusConflict, "already rolled back")
		return
	}
	if errors.Is(err, updater.ErrRollbackImageGone) || errors.Is(err, updater.ErrBusy) || errors.Is(err, updater.ErrNoHost) || errors.Is(err, stacks.ErrModifiedOutside) || errors.Is(err, stacks.ErrLinkHeld) ||
		errors.Is(err, compose.ErrDependencyNotReady) {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	if errors.Is(err, compose.ErrFileLimit) {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	h.audit(r, audit.ActionContainerRollback, res.ContainerName, map[string]int64{"history_id": req.HistoryID})
	writeJSON(w, http.StatusOK, res)
}

func (h *Handlers) PreviewUpdate(w http.ResponseWriter, r *http.Request) {
	if h.Updater == nil {
		writeError(w, http.StatusServiceUnavailable, "updater not configured")
		return
	}
	id := chi.URLParam(r, "id")
	if !h.requireContainerScope(w, r, rbac.PermContainersUpgrade, "local", id) {
		return
	}
	preview, err := h.Updater.Preview(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, preview)
}

func (h *Handlers) UpdateHistory(w http.ResponseWriter, r *http.Request) {
	if h.Updater == nil {
		writeError(w, http.StatusServiceUnavailable, "updater not configured")
		return
	}
	if h.Docker == nil {
		writeError(w, http.StatusServiceUnavailable, "docker unavailable")
		return
	}
	id := chi.URLParam(r, "id")
	scopeReq := h.containerScopeReq(r.Context(), "local", id)
	if !h.allowedOn(r, scopeReq) {
		h.writeScopeDenied(w, r, rbac.PermContainersUpdate, scopeReq, "container "+id)
		return
	}
	info, err := h.Docker.InspectContainer(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusNotFound, "container not found")
		return
	}
	name := strings.TrimPrefix(info.Name, "/")

	entries, err := h.Updater.History(r.Context(), name)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, entries)
}

// trim shortens a sha256:... digest so audit details stay compact.
func trim(s string) string {
	if strings.HasPrefix(s, "sha256:") && len(s) > 19 {
		return s[:19]
	}
	return s
}

// allowStackRebuild additionally requires stacks.deploy when the update
// rebuilds the container from its stack's compose.yaml, since that
// applies compose changes saved since the last deploy, and refuses stack
// files a deploy would refuse. The returned request
// carries a confirmation of such changes; the updater records it once it
// holds the stack.
func (h *Handlers) allowStackRebuild(w http.ResponseWriter, r *http.Request, containerID string) (*http.Request, bool) {
	stack := h.Updater.ManagedStack(r.Context(), containerID)
	if stack == "" {
		return r, true
	}
	if !middleware.AllowedOn(r.Context(), rbac.PermStacksDeploy, h.stackScopeReq("local", stack)) {
		h.denyPerm(w, r, rbac.PermStacksDeploy, "updating a container of stack "+stack+" needs the stacks.deploy permission")
		return nil, false
	}
	return h.allowRebuildFromFiles(w, r, stack)
}

// allowRebuildFromFiles checks the stack's files for a rebuild on the
// server's host: confirmed changes, and Dockmesh's own volumes only for an
// admin, as for a deploy.
func (h *Handlers) allowRebuildFromFiles(w http.ResponseWriter, r *http.Request, stack string) (*http.Request, bool) {
	target, err := h.Hosts.Pick("local")
	if err != nil {
		writeStackTargetError(w, err)
		return nil, false
	}
	snap, ok := h.checkStack(w, r, target, stack)
	if !ok {
		return nil, false
	}
	env, err := h.mergeGlobalEnv(r.Context(), snap.Detail.Env)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return nil, false
	}
	if h.refuseOwnMountsDeploy(w, r.WithContext(deploy.WithSnapshotFiles(r.Context(), snap)), target, stack, snap.Detail.Compose, env) {
		return nil, false
	}
	if c := h.confirmation(r, snap); c != nil {
		r = r.WithContext(stacks.WithConfirmation(r.Context(), c))
	}
	return r, true
}

// writeIfSwarmTask answers 409 for a task container of a Swarm service
// before an operation is recorded for it; the updater refuses it again.
func (h *Handlers) writeIfSwarmTask(w http.ResponseWriter, r *http.Request, containerID string) bool {
	if h.Docker == nil {
		return false
	}
	info, err := h.Docker.InspectContainer(r.Context(), containerID)
	if err != nil || info.Config == nil {
		return false
	}
	if svc := swarmtask.Service(info.Config.Labels); svc != "" {
		writeSwarmManaged(w, svc)
		return true
	}
	return false
}

func writeSwarmManaged(w http.ResponseWriter, service string) {
	writeJSON(w, http.StatusConflict, newSwarmSkip("", service))
}

func newSwarmSkip(containerID, service string) swarmSkip {
	return swarmSkip{
		ContainerID: containerID,
		Error:       (&swarmtask.ManagedError{Service: service}).Error(),
		Code:        codeSwarmManaged,
		Service:     service,
	}
}

const codeSwarmManaged = "swarm_managed"

// swarmSkip is a container an update refused because Swarm manages it.
type swarmSkip struct {
	ContainerID string `json:"container_id,omitempty"`
	Error       string `json:"error"`
	Code        string `json:"code"`
	Service     string `json:"service"`
}
