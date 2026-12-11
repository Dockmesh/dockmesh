package handlers

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/rbac"

	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/stacks"
	"github.com/go-chi/chi/v5"
)

// GetStackDependencies returns the list of stacks this stack depends
// on (direct edges only) and, separately, the stacks that depend on
// it (reverse edges) so the UI can show both directions at a glance.
//
//	GET /api/v1/stacks/{name}/dependencies
//
// P.12.7.
func (h *Handlers) GetStackDependencies(w http.ResponseWriter, r *http.Request) {
	if h.Dependencies == nil {
		writeError(w, http.StatusServiceUnavailable, "dependency store not configured")
		return
	}
	name := chi.URLParam(r, "name")
	deps, err := h.Dependencies.Get(r.Context(), name)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	dependents, err := h.Dependencies.Dependents(r.Context(), name)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	deps, _ = h.visibleStacks(r, deps)
	dependents, _ = h.visibleStacks(r, dependents)
	writeJSON(w, http.StatusOK, map[string]any{
		"stack_name": name,
		"depends_on": deps,
		"dependents": dependents,
	})
}

// visibleStacks splits names into the stacks the caller may view and the
// number of the others, whose names must not reach the caller.
func (h *Handlers) visibleStacks(r *http.Request, names []string) ([]string, int) {
	if h.callerUnscoped(r) {
		return names, 0
	}
	out := make([]string, 0, len(names))
	for _, n := range names {
		if h.stackVisible(r, n) {
			out = append(out, n)
		}
	}
	return out, len(names) - len(out)
}

// dependentsConflict is the 409 for a stack others depend on; stacks the
// caller can't view are only counted.
func (h *Handlers) dependentsConflict(w http.ResponseWriter, r *http.Request, errText string, deps []string, consequence string) {
	visible, hidden := h.visibleStacks(r, deps)
	names := strings.Join(visible, ", ")
	if hidden > 0 {
		if names != "" {
			names += " and "
		}
		names += fmt.Sprintf("%d stack(s) you can't view", hidden)
	}
	writeJSON(w, http.StatusConflict, map[string]any{
		"error":        errText,
		"dependents":   visible,
		"force_needed": true,
		"message":      "The following stacks depend on this one: " + names + ". " + consequence,
	})
}

type setStackDependenciesRequest struct {
	DependsOn []string `json:"depends_on"`
}

// SetStackDependencies replaces the full list of dependencies for a
// stack. Cycle detection runs against the full graph; a request that
// would close a loop is rejected with 422. Unknown stack names in the
// list aren't rejected here — operators legitimately create edges
// before the depending stack exists (e.g. declaring a future `worker`
// stack that depends on `postgres` up front).
//
//	PUT /api/v1/stacks/{name}/dependencies
//	Body: { "depends_on": ["postgres", "redis"] }
//
// P.12.7.
func (h *Handlers) SetStackDependencies(w http.ResponseWriter, r *http.Request) {
	if h.Dependencies == nil {
		writeError(w, http.StatusServiceUnavailable, "dependency store not configured")
		return
	}
	name := chi.URLParam(r, "name")
	var req setStackDependenciesRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	for _, dep := range req.DependsOn {
		if res := h.stackRes(r, dep); !middleware.AllowedOn(r.Context(), rbac.PermStacksDeploy, res) {
			h.writeScopeDenied(w, r, rbac.PermStacksDeploy, res, "dependency stack "+dep)
			return
		}
	}
	// Edges to stacks the caller can't view are not in what they were
	// shown, so they are kept rather than replaced.
	if !h.callerUnscoped(r) {
		current, err := h.Dependencies.Get(r.Context(), name)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		for _, d := range current {
			if !h.stackVisible(r, d) && !slices.Contains(req.DependsOn, d) {
				req.DependsOn = append(req.DependsOn, d)
			}
		}
	}
	if err := h.Dependencies.Set(r.Context(), name, req.DependsOn); err != nil {
		if errors.Is(err, stacks.ErrDependencyCycle) {
			writeError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	h.audit(r, audit.ActionStackUpdate, name, map[string]any{
		"action":     "dependencies-set",
		"depends_on": req.DependsOn,
	})
	// Re-read so the response reflects the post-dedup canonical set.
	deps, _ := h.Dependencies.Get(r.Context(), name)
	writeJSON(w, http.StatusOK, map[string]any{
		"stack_name": name,
		"depends_on": deps,
	})
}
