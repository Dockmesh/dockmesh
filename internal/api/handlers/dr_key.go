package handlers

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/secrets"
	"github.com/dockmesh/dockmesh/internal/secretsdb"
)

// ExportBackupKey returns the age private key used to encrypt stack .env
// files and the system-backup archive. Downloaded once per install, stored
// out of band, and needed for DR because the key lives INSIDE the
// encrypted backup otherwise (FINDING-37).
//
//	GET /api/v1/system/backup-key/export
//
// Needs the key export extra on everything. Every call is audited so a
// stolen key leaves a trail.
func (h *Handlers) ExportBackupKey(w http.ResponseWriter, r *http.Request) {
	if !middleware.AccessOf(r.Context()).AllowsGlobally(rbac.PermBackupsKeyExport) {
		h.denyPerm(w, r, rbac.PermBackupsKeyExport, "exporting the backup key needs the key export extra on everything")
		return
	}
	if h.Secrets == nil {
		writeError(w, http.StatusServiceUnavailable, "secrets service not configured")
		return
	}
	body, err := h.Secrets.ExportKeyFile()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	h.audit(r, audit.ActionBackupKeyExport, "system", nil)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="dockmesh-backup-key.txt"`)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(body))
}

// RotateSecretsKey replaces the secrets key and seals every stored secret
// and every stack `.env.age` with the new one, like `dockmesh secrets
// rotate` but without a restart.
//
//	POST /api/v1/system/secrets/rotate
//
// Admin-only (enforced at router level).
func (h *Handlers) RotateSecretsKey(w http.ResponseWriter, r *http.Request) {
	if h.Secrets == nil {
		writeError(w, http.StatusServiceUnavailable, "secrets service not configured")
		return
	}
	if h.Stacks == nil {
		writeError(w, http.StatusServiceUnavailable, "stacks manager not configured")
		return
	}
	if !h.Secrets.Enabled() {
		writeError(w, http.StatusBadRequest, "secrets encryption is disabled on this server")
		return
	}
	// A client that hangs up must not stop the rotation halfway.
	res, err := secretsdb.Rotate(context.WithoutCancel(r.Context()), h.Secrets, h.Stacks, h.DB)
	if errors.Is(err, secrets.ErrRotationRunning) {
		writeError(w, http.StatusConflict, "a key rotation is already running")
		return
	}
	if err != nil {
		slog.Error("secrets: rotate key", "err", err)
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	details := map[string]any{
		"reencrypted":         res.Stacks,
		"reencrypted_secrets": res.Secrets,
		"old_public":          res.OldRecipient,
		"new_public":          h.Secrets.PublicRecipient(),
	}
	if len(res.Left) > 0 {
		details["unreadable"] = res.Left
	}
	if res.Late {
		details["incomplete"] = true
	}
	h.audit(r, "secrets.rotate", "system", details)
	writeJSON(w, http.StatusOK, map[string]any{
		"reencrypted":         res.Stacks,
		"reencrypted_secrets": res.Secrets,
		"unreadable":          append([]string{}, res.Left...),
		"incomplete":          res.Late,
		"old_recipient":       res.OldRecipient,
		"new_recipient":       h.Secrets.PublicRecipient(),
	})
}
