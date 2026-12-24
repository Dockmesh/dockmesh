package handlers

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"path"

	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/go-chi/chi/v5"
)

type volumeRequest struct {
	Name   string            `json:"name"`
	Driver string            `json:"driver"`
	Labels map[string]string `json:"labels,omitempty"`
}

// volumeRow flattens the docker volume fields alongside host metadata
// so the frontend sees Name, Driver, Scope, host_id, host_name at
// the same level. We convert the `any` volume to a map and inject
// the host fields — this avoids the nesting problem that struct
// embedding can't solve for `any`.
type volumeRow = map[string]any

func (h *Handlers) ListVolumes(w http.ResponseWriter, r *http.Request) {
	hostID := r.URL.Query().Get("host")

	if host.IsAll(hostID) && h.Hosts != nil {
		targets := h.filterHostsByScope(r, h.Hosts.PickAll(r.Context()))
		res := host.FanOut(r.Context(), targets, func(ctx context.Context, hh host.Host) ([]volumeRow, error) {
			list, err := hh.ListVolumes(ctx)
			if err != nil {
				return nil, err
			}
			rows := make([]volumeRow, 0, len(list))
			for _, v := range list {
				row := toMap(v)
				if !h.inReadScope(r, hh.ID(), composeProjectLabel(row["Labels"])) {
					continue
				}
				row["host_id"] = hh.ID()
				row["host_name"] = hh.Name()
				rows = append(rows, row)
			}
			return rows, nil
		})
		writeJSON(w, http.StatusOK, res)
		return
	}

	target, err := h.pickHost(r)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	if !h.requireHostAccess(w, r, target.ID()) {
		return
	}
	vols, err := target.ListVolumes(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]any, 0, len(vols))
	for _, v := range vols {
		if h.inReadScope(r, target.ID(), composeProjectLabel(toMap(v)["Labels"])) {
			out = append(out, v)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// composeProjectLabel returns the compose project from a decoded Docker
// labels map, or "" when there is none.
func composeProjectLabel(labels any) string {
	m, _ := labels.(map[string]any)
	proj, _ := m["com.docker.compose.project"].(string)
	return proj
}

func (h *Handlers) InspectVolume(w http.ResponseWriter, r *http.Request) {
	// Inspect is single-host. Frontend passes ?host=<id> when navigating
	// from all-mode so we route to the correct daemon.
	target, err := h.pickHost(r)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	vol, err := target.InspectVolume(r.Context(), chi.URLParam(r, "name"))
	if err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	if !h.inReadScope(r, target.ID(), vol.Labels["com.docker.compose.project"]) {
		h.denyPerm(w, r, rbac.PermVolumesView, "out of scope: your role does not include this volume")
		return
	}
	writeJSON(w, http.StatusOK, vol)
}

func (h *Handlers) CreateVolume(w http.ResponseWriter, r *http.Request) {
	target, err := h.pickHost(r)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	scopeReq := h.hostScopeReq(target.ID())
	if !h.allowedOn(r, scopeReq) {
		h.writeScopeDenied(w, r, rbac.PermVolumesCreate, scopeReq, "")
		return
	}
	var req volumeRequest
	if err := decodeJSON(r, &req); err != nil || req.Name == "" {
		writeError(w, http.StatusBadRequest, "name required")
		return
	}
	vol, err := target.CreateVolume(r.Context(), req.Name, req.Driver, req.Labels)
	if err != nil {
		// Reuse the image-error classifier — docker returns similar
		// "plugin not found" strings for volume driver lookup failures.
		writeError(w, imageErrorStatus(err), err.Error())
		return
	}
	h.audit(r, audit.ActionVolumeCreate, req.Name, map[string]string{"host": target.ID()})
	writeJSON(w, http.StatusCreated, vol)
}

func (h *Handlers) RemoveVolume(w http.ResponseWriter, r *http.Request) {
	target, err := h.pickHost(r)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	scopeReq := h.hostScopeReq(target.ID())
	if !h.allowedOn(r, scopeReq) {
		h.writeScopeDenied(w, r, rbac.PermVolumesDelete, scopeReq, "")
		return
	}
	name := chi.URLParam(r, "name")
	if !h.requireVolumeNotOwn(w, r, target.ID(), name) {
		return
	}
	force := r.URL.Query().Get("force") == "true"
	if err := target.RemoveVolume(r.Context(), name, force); err != nil {
		writeError(w, imageErrorStatus(err), err.Error())
		return
	}
	h.audit(r, audit.ActionVolumeRemove, name, map[string]string{"host": target.ID()})
	w.WriteHeader(http.StatusNoContent)
}

// BrowseVolume lists one directory level inside a volume. Admin-only
// (wired at the router layer) and audited — browsing production data
// is a sensitive operation, the audit trail is the only way to
// reconstruct what was read after the fact. P.11.8.
func (h *Handlers) BrowseVolume(w http.ResponseWriter, r *http.Request) {
	target, err := h.pickHost(r)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	if !h.requireHostAccess(w, r, target.ID()) {
		return
	}
	scopeReq := h.hostScopeReq(target.ID())
	if !h.allowedOn(r, scopeReq) {
		h.writeScopeDenied(w, r, rbac.PermVolumesBrowse, scopeReq, "host "+target.ID())
		return
	}
	name := chi.URLParam(r, "name")
	if !h.requireVolumeNotOwn(w, r, target.ID(), name) {
		return
	}
	sub := r.URL.Query().Get("path")
	entries, err := target.VolumeBrowseEntries(r.Context(), name, sub)
	if err != nil {
		writeError(w, mapBrowseStatus(err), err.Error())
		return
	}
	h.audit(r, audit.ActionVolumeBrowse, name, map[string]string{"path": sub, "host": target.ID()})
	writeJSON(w, http.StatusOK, entries)
}

// ReadVolumeFile returns the first 1 MiB of a file inside a volume.
// Binary files are flagged so the frontend can show a download button
// instead of a garbled preview. P.11.8.
func (h *Handlers) ReadVolumeFile(w http.ResponseWriter, r *http.Request) {
	target, err := h.pickHost(r)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	if !h.requireHostAccess(w, r, target.ID()) {
		return
	}
	scopeReq := h.hostScopeReq(target.ID())
	if !h.allowedOn(r, scopeReq) {
		h.writeScopeDenied(w, r, rbac.PermVolumesBrowse, scopeReq, "host "+target.ID())
		return
	}
	name := chi.URLParam(r, "name")
	if !h.requireVolumeNotOwn(w, r, target.ID(), name) {
		return
	}
	sub := r.URL.Query().Get("path")
	if sub == "" {
		writeError(w, http.StatusBadRequest, "path is required")
		return
	}
	res, err := target.VolumeReadFile(r.Context(), name, sub, 0)
	if err != nil {
		writeError(w, mapBrowseStatus(err), err.Error())
		return
	}
	h.audit(r, audit.ActionVolumeReadFile, name, map[string]string{"path": sub, "host": target.ID()})
	writeJSON(w, http.StatusOK, res)
}

// DownloadVolumeFile streams a whole file inside a volume as an
// attachment, for files past the preview cap and binary files.
//
//	GET /api/v1/volumes/{name}/browse/download?path=/data/app.db
func (h *Handlers) DownloadVolumeFile(w http.ResponseWriter, r *http.Request) {
	target, err := h.pickHost(r)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	if !h.requireHostAccess(w, r, target.ID()) {
		return
	}
	scopeReq := h.hostScopeReq(target.ID())
	if !h.allowedOn(r, scopeReq) {
		h.writeScopeDenied(w, r, rbac.PermVolumesBrowse, scopeReq, "host "+target.ID())
		return
	}
	name := chi.URLParam(r, "name")
	if !h.requireVolumeNotOwn(w, r, target.ID(), name) {
		return
	}
	sub := r.URL.Query().Get("path")
	if sub == "" {
		writeError(w, http.StatusBadRequest, "path is required")
		return
	}
	rc, err := target.VolumeDownloadFile(r.Context(), name, sub)
	if err != nil {
		writeError(w, mapBrowseStatus(err), err.Error())
		return
	}
	defer rc.Close()
	// A refused path can arrive as the stream's first error; peeking keeps
	// it a proper error response instead of a broken download.
	br := bufio.NewReaderSize(rc, 32<<10)
	if _, err := br.Peek(1); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, mapBrowseStatus(err), err.Error())
		return
	}
	h.audit(r, audit.ActionVolumeReadFile, name, map[string]string{"path": sub, "host": target.ID(), "mode": "download"})
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", "attachment; filename=\""+sanitizeFilename(path.Base(sub))+"\"")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = io.Copy(w, br)
}

// mapBrowseStatus picks a reasonable HTTP code for the shared
// host-package browse errors so the UI can branch without string
// sniffing.
func mapBrowseStatus(err error) int {
	switch {
	case err == nil:
		return http.StatusOK
	case errors.Is(err, host.ErrVolumePathEscape),
		errors.Is(err, host.ErrVolumePathTooLong),
		errors.Is(err, host.ErrVolumeNotDir),
		errors.Is(err, host.ErrVolumeNotFile),
		errors.Is(err, host.ErrContainerPathInvalid),
		errors.Is(err, host.ErrContainerNotDir),
		errors.Is(err, host.ErrContainerNotFile),
		errors.Is(err, host.ErrContainerPathDenied),
		errors.Is(err, host.ErrContainerSymlink),
		errors.Is(err, host.ErrContainerDirTooLarge),
		errors.Is(err, host.ErrContainerModeInvalid),
		errors.Is(err, host.ErrContainerMountBelow):
		return http.StatusBadRequest
	case errors.Is(err, host.ErrContainerFilesRefused):
		return http.StatusForbidden
	case errors.Is(err, host.ErrContainerFileTooLarge):
		return http.StatusRequestEntityTooLarge
	case errors.Is(err, host.ErrVolumeMountpointMissing),
		errors.Is(err, host.ErrContainerNoRm),
		errors.Is(err, host.ErrAgentNoContainerFiles),
		errors.Is(err, host.ErrAgentNoVolumeDownload):
		return http.StatusConflict
	case errors.Is(err, host.ErrAgentOffline), errors.Is(err, host.ErrNoDocker):
		return http.StatusServiceUnavailable
	default:
		if errors.Is(err, fs.ErrNotExist) {
			return http.StatusNotFound
		}
		return http.StatusInternalServerError
	}
}

func (h *Handlers) PruneVolumes(w http.ResponseWriter, r *http.Request) {
	target, err := h.pickHost(r)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	scopeReq := h.hostScopeReq(target.ID())
	if !h.allowedOn(r, scopeReq) {
		h.writeScopeDenied(w, r, rbac.PermVolumesDelete, scopeReq, "host "+target.ID())
		return
	}
	report, err := target.PruneVolumes(r.Context())
	if err != nil {
		writeError(w, imageErrorStatus(err), err.Error())
		return
	}
	h.audit(r, audit.ActionVolumePrune, "", map[string]any{
		"space_reclaimed": report.SpaceReclaimed,
		"host":            target.ID(),
	})
	writeJSON(w, http.StatusOK, report)
}

// toMap converts an arbitrary struct to a map[string]any via JSON
// round-trip. Used to flatten volume data alongside host metadata.
func toMap(v any) map[string]any {
	b, _ := json.Marshal(v)
	m := make(map[string]any)
	_ = json.Unmarshal(b, &m)
	return m
}
