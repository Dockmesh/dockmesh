package handlers

import (
	"errors"
	"log/slog"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/envfile"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/stacklock"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

// maxEnvImport bounds a pasted or uploaded .env; the request body may be
// larger, for JSON escapes and the replace list.
const (
	maxEnvImport     = 1 << 20
	maxEnvImportBody = 6*maxEnvImport + 64<<10
)

type envImportRequest struct {
	Content string `json:"content"`
	// Apply writes the import; without it the answer is the preview.
	Apply bool `json:"apply"`
	// Replace names the changed keys that take the pasted value; other
	// changed keys keep theirs.
	Replace    []string `json:"replace"`
	EnvVersion string   `json:"env_version"`
}

type envImportRow struct {
	Key     string `json:"key"`
	Status  string `json:"status"`
	Secret  bool   `json:"secret,omitempty"`
	Value   string `json:"value,omitempty"`
	Current string `json:"current,omitempty"`
}

// ImportStackEnv previews or applies a pasted .env: keys are read with
// docker compose's rules, new keys are added, changed keys take the
// pasted value only when named in replace. Values of keys that look like
// secrets are not returned.
func (h *Handlers) ImportStackEnv(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	scopeReq := h.stackRes(r, name)
	if !h.allowedOn(r, scopeReq) {
		h.writeScopeDenied(w, r, rbac.PermStacksUpdate, scopeReq, "stack "+name)
		return
	}
	if !h.canReadStackEnv(r, name) {
		h.writeScopeDenied(w, r, rbac.PermStacksDeploy, scopeReq, "stack "+name)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxEnvImportBody)
	var req envImportRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	if len(req.Content) > maxEnvImport {
		writeError(w, http.StatusRequestEntityTooLarge, "the .env to import is larger than 1 MiB")
		return
	}
	reading := h.Stacks.EnvReading(r.Context(), name)
	if !req.Apply {
		d, err := h.Stacks.Get(name)
		if err != nil {
			writeStackError(w, err)
			return
		}
		rows, err := envfile.PlanImport(d.Env, req.Content, reading)
		if err != nil {
			writeEnvImportError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"rows": envImportRows(rows), "env_version": d.EnvVersion, "env_reading": string(reading)})
		return
	}

	release, ok := h.guardStack(w, r, name, stacklock.OpSave)
	if !ok {
		return
	}
	defer release()
	if !h.stillInScope(w, r, rbac.PermStacksUpdate, name) {
		return
	}
	d, err := h.Stacks.Get(name)
	if err != nil {
		writeStackError(w, err)
		return
	}
	if req.EnvVersion != "" && req.EnvVersion != d.EnvVersion {
		writeError(w, http.StatusConflict, "the stack's .env changed since the preview; review the import again")
		return
	}
	env, written, err := envfile.ApplyImport(d.Env, req.Content, reading, req.Replace)
	if err != nil {
		writeEnvImportError(w, err)
		return
	}
	if len(written) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"written": []string{}})
		return
	}
	ids, err := h.hostsOfStack(r.Context(), name)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if h.refuseOwnMountsSave(w, r, name, d.Compose, env, ids...) {
		return
	}
	if _, _, err := h.Stacks.Save(name, stacks.SaveInput{
		Compose:        d.Compose,
		Env:            env,
		ComposeVersion: d.ComposeVersion,
		EnvVersion:     d.EnvVersion,
	}); err != nil {
		var conflict *stacks.ConflictError
		if errors.As(err, &conflict) {
			writeError(w, http.StatusConflict, "the stack's .env changed since the preview; review the import again")
			return
		}
		slog.Error("import .env", "stack", name, "err", err)
		writeStackError(w, err)
		return
	}
	h.forgetSwarmChanges(name)
	h.audit(r, audit.ActionStackUpdate, name, map[string]any{"action": "import-env", "keys": written})
	writeJSON(w, http.StatusOK, map[string]any{"written": written})
}

func envImportRows(rows []envfile.ImportRow) []envImportRow {
	out := make([]envImportRow, 0, len(rows))
	for _, r := range rows {
		row := envImportRow{Key: r.Key, Status: r.Status, Secret: envfile.LooksSecret(r.Key, r.Value) || envfile.LooksSecret(r.Key, r.Current)}
		if !row.Secret {
			row.Value, row.Current = r.Value, r.Current
		}
		out = append(out, row)
	}
	return out
}

func writeEnvImportError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, envfile.ErrUnreadable):
		writeError(w, http.StatusUnprocessableEntity, "docker compose's rules can't read this .env; check the quotes and ${...} on every line")
	case errors.Is(err, envfile.ErrImportUnwritable):
		writeError(w, http.StatusUnprocessableEntity, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, "could not import the .env")
	}
}
