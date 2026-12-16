package handlers

import (
	"context"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/rbac"
)

// SetHostComposeEngine chooses what deploys the stacks of a host. Running
// containers stay as they are until the next deploy.
//
//	PUT /api/v1/hosts/{id}/compose-engine
func (h *Handlers) SetHostComposeEngine(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	scopeReq := h.hostScopeReq(id)
	if !h.allowedOn(r, scopeReq) {
		h.writeScopeDenied(w, r, rbac.PermHostsUpdate, scopeReq, "host "+id)
		return
	}
	if !h.requireHostAccess(w, r, id) {
		return
	}
	if h.Hosts == nil || h.Hosts.Engines() == nil {
		writeError(w, http.StatusServiceUnavailable, "compose engine settings unavailable")
		return
	}
	if id != "local" {
		if h.Agents == nil {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		if _, err := h.Agents.Get(r.Context(), id); errors.Is(err, agents.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not found")
			return
		} else if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	var req struct {
		Engine string `json:"engine"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	engine, err := compose.ParseEngine(req.Engine)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	before := h.Hosts.Engines().Get(id)
	if err := h.Hosts.Engines().Set(r.Context(), id, engine); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	h.audit(r, audit.ActionHostComposeEngine, "host:"+id, map[string]any{"engine": engine, "previous": before})
	writeJSON(w, http.StatusOK, h.Hosts.Engine(id))
}

// stackEngine is the engine the next deploy of a host stack uses.
func (h *Handlers) stackEngine(ctx context.Context, name string) compose.Engine {
	if h.Hosts == nil {
		return compose.EngineClassic
	}
	return h.Hosts.Engine(h.stackTargetRes(ctx, name).HostID).Active
}
