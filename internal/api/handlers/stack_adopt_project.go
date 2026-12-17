package handlers

import (
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"path/filepath"
	"slices"
	"strings"

	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/envfile"
	"github.com/dockmesh/dockmesh/internal/projectfiles"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/stacks/adopt"
)

type adoptPreviewRequest struct {
	Name    string `json:"name"`
	HostID  string `json:"host_id"`
	WithEnv bool   `json:"with_env"`
}

// adoptFromProject asks the adopt to take the .env and the referenced
// files from the project folder, as the preview with Sum showed them.
type adoptFromProject struct {
	WithEnv bool   `json:"with_env"`
	Sum     string `json:"sum"`
}

type adoptEnvVar struct {
	Key    string `json:"key"`
	Value  string `json:"value,omitempty"`
	Secret bool   `json:"secret,omitempty"`
}

type adoptPreviewResponse struct {
	Dir           string                 `json:"dir"`
	Compose       string                 `json:"compose"`
	ComposeFiles  []projectfiles.File    `json:"compose_files"`
	HasEnv        bool                   `json:"has_env"`
	Env           []adoptEnvVar          `json:"env,omitempty"`
	EnvUnreadable bool                   `json:"env_unreadable,omitempty"`
	Files         []projectfiles.File    `json:"files"`
	Skipped       []projectfiles.Skipped `json:"skipped"`
	Sum           string                 `json:"sum"`
}

// AdoptPreview reads the files of a running compose project from the folder
// its containers' labels name, for the adopt dialog to pre-fill. Values of
// .env keys that look like secrets are not returned.
func (h *Handlers) AdoptPreview(w http.ResponseWriter, r *http.Request) {
	svc := h.adoptService()
	if svc == nil {
		writeError(w, http.StatusServiceUnavailable, "stacks or hosts not configured")
		return
	}
	var req adoptPreviewRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	if req.HostID == "" {
		req.HostID = "local"
	}
	if !h.stackAdoptAllowed(w, r, req.Name, req.HostID) {
		return
	}
	p, err := svc.ReadProject(r.Context(), req.HostID, req.Name, req.WithEnv, h.adoptRefusedDirs())
	if err != nil {
		writeAdoptProjectError(w, req.Name, err)
		return
	}
	resp := adoptPreviewResponse{
		Dir:          p.Dir,
		Compose:      string(p.Compose),
		ComposeFiles: p.ComposeFiles,
		HasEnv:       p.HasEnv,
		Files:        p.Files,
		Skipped:      p.Skipped,
		Sum:          p.Sum(),
	}
	if p.Env != nil {
		resp.Env, resp.EnvUnreadable = previewEnv(string(p.Env.Content))
	}
	h.audit(r, audit.ActionStackAdoptPreview, req.Name, map[string]any{
		"host_id": req.HostID, "project_dir": p.Dir, "with_env": req.WithEnv,
	})
	writeJSON(w, http.StatusOK, resp)
}

// stackAdoptAllowed checks what an adopt needs. Its permission level
// includes stacks.deploy, which shows a stack's .env, so reading the
// project's .env needs nothing more.
func (h *Handlers) stackAdoptAllowed(w http.ResponseWriter, r *http.Request, name, hostID string) bool {
	if !h.requireHostAccess(w, r, hostID) {
		return false
	}
	if !h.requireStackCreate(w, r, rbac.PermStacksAdopt, name, hostID) {
		return false
	}
	if !h.callerIsAdmin(r) && h.projectHasOwnContainer(r.Context(), hostID, name) {
		h.denyPerm(w, r, rbac.PermSystemUpdate, "only an admin can adopt a project that runs Dockmesh's own containers")
		return false
	}
	return true
}

// adoptRefusedDirs are Dockmesh's own folders: a project folder in or
// around them would let a label point the reader at other stacks' files.
func (h *Handlers) adoptRefusedDirs() []string {
	dirs := []string{h.Stacks.Root()}
	if c := h.RestoreConfig; c != nil {
		dirs = append(dirs, c.DataDir, c.StacksRoot)
		for _, f := range []string{c.DBPath, c.SecretsPath, c.SecretsKeyPath} {
			if f != "" {
				dirs = append(dirs, filepath.Dir(f))
			}
		}
	}
	return slices.DeleteFunc(dirs, func(d string) bool { return d == "" })
}

// previewEnv lists the .env as compose reads it. Secret-looking values are
// left out, and a parse error is not passed on: it may quote a line.
func previewEnv(content string) ([]adoptEnvVar, bool) {
	vars, err := envfile.ReadCompose(content, nil)
	if err != nil {
		return nil, true
	}
	// A value that uses ${...} can carry another key's secret in it.
	raw := map[string]string{}
	for _, kv := range envfile.ParseLegacy(content) {
		k, v, _ := strings.Cut(strings.TrimPrefix(kv, "export "), "=")
		raw[strings.TrimSpace(k)] = v
	}
	out := make([]adoptEnvVar, 0, len(vars))
	for k, v := range vars {
		e := adoptEnvVar{Key: k}
		if envfile.LooksSecret(k, v) || strings.Contains(raw[k], "$") {
			e.Secret = true
		} else {
			e.Value = v
		}
		out = append(out, e)
	}
	slices.SortFunc(out, func(a, b adoptEnvVar) int { return strings.Compare(a.Key, b.Key) })
	return out, false
}

func writeAdoptProjectError(w http.ResponseWriter, name string, err error) {
	switch {
	case errors.Is(err, adopt.ErrProjectFilesAgent):
		writeError(w, http.StatusUnprocessableEntity, "reading project files on agent hosts isn't supported yet")
	case errors.Is(err, adopt.ErrNoWorkingDir):
		writeError(w, http.StatusUnprocessableEntity, "the project's containers don't name one project folder")
	case errors.Is(err, adopt.ErrNoRunning):
		writeError(w, http.StatusUnprocessableEntity, err.Error())
	case errors.Is(err, adopt.ErrProjectChanged):
		writeError(w, http.StatusConflict, "the project files changed since they were shown; review them again")
	case errors.Is(err, projectfiles.ErrUnsafeDir):
		writeError(w, http.StatusUnprocessableEntity, "the project folder is not one Dockmesh reads from")
	case errors.Is(err, projectfiles.ErrNoComposeFile):
		writeError(w, http.StatusUnprocessableEntity, "no compose file in the project folder")
	case errors.Is(err, fs.ErrNotExist):
		writeError(w, http.StatusUnprocessableEntity, "the project folder or one of its compose files is not visible to the Dockmesh server")
	default:
		slog.Warn("read compose project files", "project", name, "err", err)
		writeError(w, http.StatusUnprocessableEntity, "the project files can't be read: "+err.Error())
	}
}
