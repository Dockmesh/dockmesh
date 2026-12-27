package handlers

import (
	"net/http"

	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/deploy"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/scaling"
	"github.com/dockmesh/dockmesh/internal/stacklock"
	"github.com/dockmesh/dockmesh/internal/stacks"
	"github.com/go-chi/chi/v5"
)

// resolveEnvOverride picks the override of a deploy (?environment=, else
// the snapshot's active one) and returns its name and the YAML merged from
// the snapshot's bytes; both are empty without an override.
func (h *Handlers) resolveEnvOverride(r *http.Request, target host.Host, snap *stacks.Snapshot, envContent string) (string, string, error) {
	requested := r.URL.Query().Get("environment")
	if requested == "" {
		requested = snap.ActiveOverride
	}
	if requested == "" {
		return "", "", nil
	}
	overlay, err := h.Stacks.OverrideContent(snap, requested)
	if err != nil {
		return "", "", err
	}
	base := []byte(snap.Detail.Compose)
	engineCtx := host.WithEngine(r.Context(), target)
	if requested != snap.ActiveOverride {
		if err := deploy.AddReferencedFiles(engineCtx, h.globalVars(), h.Stacks, snap, base, requested, overlay); err != nil {
			return "", "", err
		}
	}
	dir, err := h.Stacks.Dir(snap.Name)
	if err != nil {
		return "", "", err
	}
	ctx := deploy.WithSnapshotFiles(engineCtx, snap)
	merged, err := compose.MergeEnvironmentContent(ctx, dir, snap.Name, envContent, requested, base, overlay, host.ResolvesStackPaths(target))
	if err != nil {
		return "", "", err
	}
	return requested, merged, nil
}

// ListEnvironments returns every compose.<name>.yaml overlay found in
// the stack directory, plus the currently-active default from the
// meta file.
//
//	GET /api/v1/stacks/{name}/environments
func (h *Handlers) ListEnvironments(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	dir, err := h.Stacks.Dir(name)
	if err != nil {
		writeStackError(w, err)
		return
	}
	available, err := compose.DiscoverEnvironments(dir)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	var active string
	if meta, err := scaling.LoadMeta(dir); err == nil && meta != nil {
		active = meta.ActiveEnvironment
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"stack_name": name,
		"active":     active,
		"available":  available,
	})
}

type setActiveEnvironmentRequest struct {
	// Name of the overlay file without prefix/suffix — e.g. "prod" for
	// compose.prod.yaml. Empty string clears the default (deploys use
	// the base compose.yaml unless ?environment= overrides).
	Active string `json:"active"`
}

// SetActiveEnvironment writes `active_environment` into the stack's
// .dockmesh.meta.json. The value is validated against the naming rule
// (lowercase letters, digits, dashes, underscores) but NOT against the
// list of existing overlay files on disk — operators legitimately set
// the default ahead of adding the overlay file (git-synced stacks land
// the files later in the sync cycle).
//
//	PUT /api/v1/stacks/{name}/environments/active
//	Body: { "active": "prod" }
func (h *Handlers) SetActiveEnvironment(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	dir, err := h.Stacks.Dir(name)
	if err != nil {
		writeStackError(w, err)
		return
	}
	var req setActiveEnvironmentRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	if err := compose.ValidateEnvironmentName(req.Active); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	release, ok := h.guardStack(w, r, name, stacklock.OpEnvironment)
	if !ok {
		return
	}
	defer release()

	if err := h.updateMeta(name, dir, func(meta *scaling.MetaFile) bool {
		meta.ActiveEnvironment = req.Active
		return true
	}); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	h.audit(r, audit.ActionStackUpdate, name, map[string]any{
		"action": "set-active-environment",
		"active": req.Active,
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"stack_name": name,
		"active":     req.Active,
	})
}
