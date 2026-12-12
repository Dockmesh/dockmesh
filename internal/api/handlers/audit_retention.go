package handlers

import (
	"errors"
	"net/http"

	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/rbac"
)

// GetAuditRetention returns the current retention config + a preview
// of what the next run would prune.
func (h *Handlers) GetAuditRetention(w http.ResponseWriter, r *http.Request) {
	if h.AuditRetention == nil {
		writeError(w, http.StatusServiceUnavailable, "audit retention service not configured")
		return
	}
	cfg := h.AuditRetention.Config()
	preview, err := h.AuditRetention.Preview(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"config":            cfg,
		"preview":           preview,
		"default_local_dir": h.AuditRetention.DefaultLocalDir(),
	})
}

// UpdateAuditRetention validates + persists a new config through the
// settings store. Does NOT run the job — use /run for that.
func (h *Handlers) UpdateAuditRetention(w http.ResponseWriter, r *http.Request) {
	if h.AuditRetention == nil || h.Settings == nil {
		writeError(w, http.StatusServiceUnavailable, "audit retention service not configured")
		return
	}
	var cfg audit.RetentionConfig
	if err := decodeJSON(r, &cfg); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	if !h.checkAuditLocalDir(w, r, cfg.LocalDir) {
		return
	}
	if err := audit.SaveConfig(r.Context(), h.Settings.Set, cfg); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	h.audit(r, "audit.retention_configure", cfg.Mode, map[string]any{
		"days":      cfg.Days,
		"target_id": cfg.TargetID,
	})
	h.GetAuditRetention(w, r)
}

// checkAuditLocalDir refuses an audit archive folder the unit writer
// would refuse, and a new one from a caller without system.upgrade: it
// becomes writable for the service like the backup roots. The page sends
// the default folder back, so that one needs no extra permission.
func (h *Handlers) checkAuditLocalDir(w http.ResponseWriter, r *http.Request, dir string) bool {
	if dir == "" {
		return true
	}
	if err := h.AuditRetention.CheckLocalDir(dir); err != nil {
		writeError(w, http.StatusBadRequest, "local_dir: "+err.Error())
		return false
	}
	if dir == h.Settings.Stored(audit.RetentionLocalDir) || (h.AuditRetention != nil && dir == h.AuditRetention.DataDirDefault()) {
		return true
	}
	if !middleware.AccessOf(r.Context()).AllowsGlobally(rbac.PermSystemUpgrade) {
		h.denyPerm(w, r, rbac.PermSystemUpgrade, "changing local_dir needs the system.upgrade permission")
		return false
	}
	return true
}

// RunAuditRetention kicks off a one-shot retention pass. Admins can
// use this after changing the config to see the effect immediately
// without waiting for 03:00.
func (h *Handlers) RunAuditRetention(w http.ResponseWriter, r *http.Request) {
	if h.AuditRetention == nil {
		writeError(w, http.StatusServiceUnavailable, "audit retention service not configured")
		return
	}
	res, err := h.AuditRetention.Run(r.Context())
	if errors.Is(err, audit.ErrRetentionRunning) {
		writeError(w, http.StatusConflict, "a retention run is already going on")
		return
	}
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	h.audit(r, "audit.retention_run", res.Mode, map[string]any{
		"pruned":   res.Pruned,
		"archived": res.Archived,
	})
	writeJSON(w, http.StatusOK, res)
}
