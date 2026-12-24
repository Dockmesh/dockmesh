package handlers

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/stacklock"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

// writeLinksHeld answers 409 with the links that keep a stack from being
// used. The token is empty when they can only be replaced.
func writeLinksHeld(w http.ResponseWriter, held *stacks.LinkError) {
	writeJSON(w, http.StatusConflict, map[string]any{
		"error":         held.Error(),
		"code":          "stack_links_held",
		"stack":         held.Stack,
		"links":         held.Links,
		"confirm_token": held.Token(),
	})
}

type confirmLinksRequest struct {
	ConfirmToken string `json:"confirm_token"`
}

// ConfirmStackLinks lets the stack use files that are links into other
// stacks' folders. Whoever may read this stack's environment sees the
// content from then on, so the caller must be able to read the environment
// of every stack the links lead into.
func (h *Handlers) ConfirmStackLinks(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	scopeReq := h.stackRes(r, name)
	if !h.allowedOn(r, scopeReq) {
		h.writeScopeDenied(w, r, rbac.PermStacksDeploy, scopeReq, "stack "+name)
		return
	}
	var req confirmLinksRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	release, ok := h.guardStack(w, r, name, stacklock.OpSave)
	if !ok {
		return
	}
	defer release()
	if !h.stillInScope(w, r, rbac.PermStacksDeploy, name) {
		return
	}
	held, err := h.Stacks.HeldLinks(name)
	if err != nil {
		writeStackError(w, err)
		return
	}
	if held == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if token := held.Token(); token == "" || req.ConfirmToken != token {
		writeLinksHeld(w, held)
		return
	}
	admin := h.callerIsAdmin(r)
	for _, l := range held.Links {
		// A folder that is no registered stack has no scope to check.
		if !admin && (!h.Stacks.Has(l.Stack) || !h.canReadStackEnv(r, l.Stack)) {
			h.denyPerm(w, r, rbac.PermContainersEnv, "only someone who may read the environment of the stack a link leads into can confirm it")
			return
		}
	}
	if err := h.Stacks.ConfirmLinks(r.Context(), held); err != nil {
		writeStackError(w, err)
		return
	}
	links := make([]string, 0, len(held.Links))
	for _, l := range held.Links {
		links = append(links, l.String())
	}
	h.audit(r, "stack.accept_external_changes", name, map[string]any{"links": links})
	w.WriteHeader(http.StatusNoContent)
}
