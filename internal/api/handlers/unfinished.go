package handlers

import (
	"net/http"

	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/stacks"
	"github.com/go-chi/chi/v5"
)

// unfinishedAnswer is the operation on a stack's containers that has not
// succeeded, with how far it got: of the stack's containers, how many were
// created since it started.
type unfinishedAnswer struct {
	Unfinished *stacks.Unfinished `json:"unfinished"`
	Replaced   int                `json:"replaced"`
	Total      int                `json:"total"`
	// RollbackTo is the last successful deploy before it, which a roll back
	// deploys again.
	RollbackTo      *int64 `json:"rollback_to,omitempty"`
	RollbackVersion int    `json:"rollback_version,omitempty"`
}

// StackUnfinished reports a deploy, scale, rolling update or image update
// of the stack that failed halfway or was cut off by a server restart.
//
//	GET /api/v1/stacks/{name}/unfinished?host=<id>
func (h *Handlers) StackUnfinished(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	target, err := h.pickStackHost(r, name)
	if err != nil {
		writeStackTargetError(w, err)
		return
	}
	if !h.requireStackScope(w, r, rbac.PermStacksView, target.ID(), name) {
		return
	}
	var out unfinishedAnswer
	if h.Unfinished != nil {
		if out.Unfinished, err = h.Unfinished.Get(r.Context(), target.ID(), name); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	u := out.Unfinished
	if u == nil {
		writeJSON(w, http.StatusOK, out)
		return
	}
	// Errors can quote values of the stack's environment; only those who
	// may deploy the stack see them, as in the deploy history.
	if u.Error != "" && !h.allowedOn(r, h.stackScopeReq(target.ID(), name), rbac.PermStacksDeploy) {
		u.Error = "the operation failed"
	}
	if list, err := target.ListContainers(r.Context(), true); err == nil {
		for _, c := range list {
			if !compose.IsReplica(c, name) {
				continue
			}
			out.Total++
			if c.Created >= u.StartedAt.Unix() {
				out.Replaced++
			}
		}
	}
	if h.DeployHistory != nil {
		if entries, err := h.DeployHistory.List(r.Context(), name, 100); err == nil {
			for _, e := range entries {
				if e.HostID == target.ID() && e.DeployedAt.Before(u.StartedAt) && (e.Success == nil || *e.Success) {
					out.RollbackTo, out.RollbackVersion = &e.ID, e.Version
					break
				}
			}
		}
	}
	writeJSON(w, http.StatusOK, out)
}
