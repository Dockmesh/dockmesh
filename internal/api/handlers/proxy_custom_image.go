package handlers

import (
	"errors"
	"net/http"
	"strings"

	"github.com/dockmesh/dockmesh/internal/proxy"
)

// SetProxyCustomImage sets the custom Caddy image the proxy runs, or
// clears it with an empty image. The image gets the DNS credential and
// certificate key files mounted, so it needs both proxy credential
// permissions.
//
//	PUT /api/v1/proxy/custom-image
func (h *Handlers) SetProxyCustomImage(w http.ResponseWriter, r *http.Request) {
	if h.Proxy == nil {
		writeError(w, http.StatusServiceUnavailable, "proxy not configured")
		return
	}
	var req struct {
		Image string `json:"image"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	req.Image = strings.TrimSpace(req.Image)
	before, _ := h.Proxy.CustomImage()
	ranBefore := h.Proxy.VersionInfo().Image
	ch, err := h.Proxy.SetCustomImage(r.Context(), req.Image)
	after, _ := h.Proxy.CustomImage()
	switch {
	case errors.Is(err, proxy.ErrCustomImageRef):
		writeError(w, http.StatusBadRequest, err.Error())
		return
	case errors.Is(err, proxy.ErrCustomImageEnv), errors.Is(err, proxy.ErrProxyNotRunning), errors.Is(err, proxy.ErrAdminSwitchPending),
		errors.Is(err, proxy.ErrCustomImageInUse):
		writeError(w, http.StatusConflict, err.Error())
		return
	case errors.Is(err, proxy.ErrImagePull):
		h.auditDetached(r, "proxy.custom_image_update", req.Image, map[string]string{"before": before, "after": req.Image, "result": "pull failed", "error": err.Error()})
		writeError(w, http.StatusBadGateway, err.Error())
		return
	case errors.Is(err, proxy.ErrVersionSwitchFailed), errors.Is(err, proxy.ErrHealthCheckTimedOut):
		result := "rolled back"
		if errors.Is(err, proxy.ErrVersionRollbackFailed) {
			result = "rollback failed"
		}
		h.auditDetached(r, "proxy.custom_image_update", req.Image, map[string]string{"before": before, "after": req.Image, "result": result, "error": err.Error()})
		writeError(w, http.StatusBadGateway, err.Error())
		return
	case err != nil:
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if ran := ch.Info.Image; before != after || ranBefore != ran {
		h.auditDetached(r, "proxy.custom_image_update", after, map[string]string{"before": before, "after": after, "image_before": ranBefore, "image_after": ran})
	}
	writeJSON(w, http.StatusOK, ch.Info)
}
