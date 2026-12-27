package handlers

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/migration"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/stacks"
	"github.com/go-chi/chi/v5"
)

// InitiateMigration starts a new stack migration.
//
//	POST /api/v1/stacks/{name}/migrate { "target_host_id": "xxx" }
func (h *Handlers) InitiateMigration(w http.ResponseWriter, r *http.Request) {
	if h.Migrations == nil {
		writeError(w, http.StatusServiceUnavailable, "migration service unavailable")
		return
	}
	name := chi.URLParam(r, "name")
	scopeReq := h.stackRes(r, name)
	if !h.allowedOn(r, scopeReq) {
		h.writeScopeDenied(w, r, rbac.PermStacksMigrate, scopeReq, "stack "+name)
		return
	}
	var req migration.MigrateRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	if req.TargetHostID == "" {
		writeError(w, http.StatusBadRequest, "target_host_id required")
		return
	}
	if err := migration.CheckTargetKind(req.TargetKind); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// The stack will run on the target, so moving it there needs deploy
	// rights on it there.
	if target := h.stackScopeReq(req.TargetHostID, name); !h.allowedOn(r, target, rbac.PermStacksDeploy) {
		h.writeScopeDenied(w, r, rbac.PermStacksDeploy, target, "stack "+name+" on the target host")
		return
	}
	if h.refuseOwnProject(w, r, req.TargetHostID, name) {
		return
	}
	if h.refuseOwnVolumeMigration(w, r, name, req.TargetHostID) {
		return
	}
	snap, err := h.Migrations.Snapshot(r.Context(), name, req.TargetHostID)
	if err != nil {
		writeStackError(w, err)
		return
	}
	if !h.checkChanged(w, r, snap) {
		return
	}
	var confirm func(context.Context) error
	if c := h.confirmation(r, snap); c != nil {
		confirm = c.Accept
	}
	userID := middleware.UserID(r.Context())
	m, err := h.Migrations.Initiate(r.Context(), name, req.TargetHostID, userID, req.ConfirmHooks, snap, confirm)
	var unconfirmed *migration.HooksUnconfirmedError
	if errors.As(err, &unconfirmed) {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": err.Error(),
			"code":  "hooks_unconfirmed",
			"hooks": unconfirmed.Hooks,
		})
		return
	}
	if writeMigrationConflict(w, err) {
		return
	}
	if errors.Is(err, migration.ErrNamedVolumes) || errors.Is(err, migration.ErrFilesChanged) || errors.Is(err, migration.ErrSwarmStack) || errors.Is(err, migration.ErrSwarmUnclear) {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	h.audit(r, audit.ActionStackDeploy, name, map[string]any{
		"action":       "migrate",
		"migration_id": m.ID,
		"source":       m.SourceHostID,
		"target":       m.TargetHostID,
		"hooks_digest": req.ConfirmHooks,
	})
	writeJSON(w, http.StatusAccepted, m)
}

// refuseOwnVolumeMigration answers a non-admin whose migration of stack
// mounts one of Dockmesh's own volumes, or when that can't be told.
func (h *Handlers) refuseOwnVolumeMigration(w http.ResponseWriter, r *http.Request, stack, targetID string) bool {
	if h.callerIsAdmin(r) || h.Deployments == nil {
		return false
	}
	dep, err := h.Deployments.Get(r.Context(), stack)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return true
	}
	if dep == nil || dep.TargetKind == stacks.TargetCluster {
		return false
	}
	err = h.newOwnVolumeCheck().checkMigration(r.Context(), dep.HostID, targetID, stack)
	if errors.Is(err, migration.ErrOwnVolume) {
		h.denyPerm(w, r, rbac.PermSystemUpdate, err.Error())
		return true
	}
	return !h.allowOwnVolume(w, r, false, err)
}

// GetMigration returns the current state of a migration.
//
//	GET /api/v1/stacks/{name}/migrate/{id}
func (h *Handlers) GetMigration(w http.ResponseWriter, r *http.Request) {
	if h.Migrations == nil {
		writeError(w, http.StatusServiceUnavailable, "migration service unavailable")
		return
	}
	m, ok := h.stackMigration(w, r)
	if !ok {
		return
	}
	// The stack may run elsewhere by now; the record is about the two
	// hosts it moved between.
	if !h.allowedOn(r, h.stackScopeReq(m.SourceHostID, m.StackName)) && !h.allowedOn(r, h.stackScopeReq(m.TargetHostID, m.StackName)) {
		writeError(w, http.StatusNotFound, "migration not found")
		return
	}
	writeJSON(w, http.StatusOK, m)
}

// allowedOnMigration refuses a caller who lacks the route's permissions
// on the stack on either host of m, or lacks extra on the source, where
// the stack is started again. A caller who reaches neither host gets the
// same 404 as GetMigration.
func (h *Handlers) allowedOnMigration(w http.ResponseWriter, r *http.Request, m *migration.Migration, extra ...rbac.Perm) bool {
	source := h.stackScopeReq(m.SourceHostID, m.StackName)
	target := h.stackScopeReq(m.TargetHostID, m.StackName)
	if !h.allowedOn(r, source) && !h.allowedOn(r, target) {
		writeError(w, http.StatusNotFound, "migration not found")
		return false
	}
	if !h.allowedOn(r, source, extra...) {
		perm := rbac.PermStacksMigrate
		if len(extra) > 0 && h.allowedOn(r, source) {
			perm = extra[0]
		}
		h.writeScopeDenied(w, r, perm, source, "stack "+m.StackName+" on the source host")
		return false
	}
	if !h.allowedOn(r, target) {
		h.writeScopeDenied(w, r, rbac.PermStacksMigrate, target, "stack "+m.StackName+" on the target host")
		return false
	}
	return true
}

// stackMigration loads migration {id} and requires it to belong to
// stack {name}, whose scope the route already checked.
func (h *Handlers) stackMigration(w http.ResponseWriter, r *http.Request) (*migration.Migration, bool) {
	m, err := h.Migrations.Store().Get(r.Context(), chi.URLParam(r, "id"))
	if err == nil && m.StackName != chi.URLParam(r, "name") {
		err = migration.ErrNotFound
	}
	if err != nil {
		if err == migration.ErrNotFound {
			writeError(w, http.StatusNotFound, "migration not found")
		} else {
			writeError(w, http.StatusInternalServerError, err.Error())
		}
		return nil, false
	}
	return m, true
}

// visibleMigrations keeps the migrations of stacks the caller may view on
// the source or the target host.
func (h *Handlers) visibleMigrations(r *http.Request, list []*migration.Migration) []*migration.Migration {
	out := []*migration.Migration{}
	for _, m := range list {
		if middleware.AllowedOn(r.Context(), rbac.PermStacksView, h.stackScopeReq(m.SourceHostID, m.StackName)) ||
			middleware.AllowedOn(r.Context(), rbac.PermStacksView, h.stackScopeReq(m.TargetHostID, m.StackName)) {
			out = append(out, m)
		}
	}
	return out
}

// RollbackMigration triggers a manual rollback.
//
//	POST /api/v1/stacks/{name}/migrate/{id}/rollback
func (h *Handlers) RollbackMigration(w http.ResponseWriter, r *http.Request) {
	if h.Migrations == nil {
		writeError(w, http.StatusServiceUnavailable, "migration service unavailable")
		return
	}
	name := chi.URLParam(r, "name")
	scopeReq := h.stackRes(r, name)
	if !h.allowedOn(r, scopeReq) {
		h.writeScopeDenied(w, r, rbac.PermStacksMigrate, scopeReq, "stack "+name)
		return
	}
	m, ok := h.stackMigration(w, r)
	if !ok {
		return
	}
	if !h.allowedOnMigration(w, r, m, rbac.PermStacksDeploy) {
		return
	}
	if d, err := h.Stacks.Get(name); err == nil && h.refuseOwnMountsSave(w, r, name, d.Compose, d.Env, m.SourceHostID) {
		return
	}
	if err := h.Migrations.Rollback(r.Context(), m.ID, h.callerIsAdmin(r)); err != nil {
		if writeMigrationConflict(w, err) {
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	h.audit(r, audit.ActionStackDeploy, name, map[string]any{
		"action":       "migrate-rollback",
		"migration_id": m.ID,
	})
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "rollback initiated"})
}

// ListMigrations returns all migrations, newest first.
//
//	GET /api/v1/migrations?limit=100
func (h *Handlers) ListMigrations(w http.ResponseWriter, r *http.Request) {
	if h.Migrations == nil {
		writeError(w, http.StatusServiceUnavailable, "migration service unavailable")
		return
	}
	limit := 100
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	list, err := h.Migrations.Store().ListAll(r.Context(), limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	list = h.visibleMigrations(r, list)
	writeJSON(w, http.StatusOK, list)
}

// PreflightMigration runs pre-flight checks without starting a migration.
//
//	POST /api/v1/stacks/{name}/migrate/preflight { "target_host_id": "xxx" }
func (h *Handlers) PreflightMigration(w http.ResponseWriter, r *http.Request) {
	if h.Migrations == nil {
		writeError(w, http.StatusServiceUnavailable, "migration service unavailable")
		return
	}
	name := chi.URLParam(r, "name")
	scopeReq := h.stackRes(r, name)
	if !h.allowedOn(r, scopeReq) {
		h.writeScopeDenied(w, r, rbac.PermStacksMigrate, scopeReq, "stack "+name)
		return
	}
	var req migration.MigrateRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	if req.TargetHostID == "" {
		writeError(w, http.StatusBadRequest, "target_host_id required")
		return
	}
	if err := migration.CheckTargetKind(req.TargetKind); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// The result describes the target host, so it needs the same right
	// there as the migration itself.
	if target := h.stackScopeReq(req.TargetHostID, name); !h.allowedOn(r, target, rbac.PermStacksDeploy) {
		h.writeScopeDenied(w, r, rbac.PermStacksDeploy, target, "stack "+name+" on the target host")
		return
	}
	if h.refuseOwnProject(w, r, req.TargetHostID, name) {
		return
	}
	if h.refuseOwnVolumeMigration(w, r, name, req.TargetHostID) {
		return
	}
	result, err := h.Migrations.Preflight(r.Context(), name, req.TargetHostID)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// PurgeSource stops what is left of the stack on the source host.
//
//	DELETE /api/v1/stacks/{name}/migrate/{id}/source
func (h *Handlers) PurgeSource(w http.ResponseWriter, r *http.Request) {
	if h.Migrations == nil {
		writeError(w, http.StatusServiceUnavailable, "migration service unavailable")
		return
	}
	name := chi.URLParam(r, "name")
	scopeReq := h.stackRes(r, name)
	if !h.allowedOn(r, scopeReq) {
		h.writeScopeDenied(w, r, rbac.PermStacksMigrate, scopeReq, "stack "+name)
		return
	}
	m, ok := h.stackMigration(w, r)
	if !ok {
		return
	}
	if !h.allowedOnMigration(w, r, m) {
		return
	}
	if src := h.stackScopeReq(m.SourceHostID, name); !h.allowedOn(r, src, rbac.PermVolumesDelete) {
		h.writeScopeDenied(w, r, rbac.PermVolumesDelete, src, "volumes of stack "+name+" on the source host")
		return
	}
	if err := h.Migrations.PurgeSource(r.Context(), m.ID); err != nil {
		if writeMigrationConflict(w, err) {
			return
		}
		if err == migration.ErrNotFound {
			writeError(w, http.StatusNotFound, "migration not found")
		} else {
			writeError(w, http.StatusBadRequest, err.Error())
		}
		return
	}
	h.audit(r, audit.ActionStackDeploy, name, map[string]any{
		"action":       "migrate-purge-source",
		"migration_id": m.ID,
	})
	w.WriteHeader(http.StatusNoContent)
}

// ListActiveMigrations returns only in-flight migrations.
//
//	GET /api/v1/migrations/active
func (h *Handlers) ListActiveMigrations(w http.ResponseWriter, r *http.Request) {
	if h.Migrations == nil {
		writeError(w, http.StatusServiceUnavailable, "migration service unavailable")
		return
	}
	list, err := h.Migrations.Store().ListActive(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	list = h.visibleMigrations(r, list)
	writeJSON(w, http.StatusOK, list)
}
