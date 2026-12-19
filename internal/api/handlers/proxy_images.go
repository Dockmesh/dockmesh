package handlers

import (
	"errors"
	"net/http"

	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/proxy"
	"github.com/dockmesh/dockmesh/internal/proxyimage"
)

// GetProxyImageUpdates reports the image update mode and what the last
// verified channel manifest offers.
//
//	GET /api/v1/proxy/image-updates
func (h *Handlers) GetProxyImageUpdates(w http.ResponseWriter, r *http.Request) {
	if h.ProxyImages == nil {
		writeError(w, http.StatusServiceUnavailable, "proxy not configured")
		return
	}
	writeJSON(w, http.StatusOK, h.ProxyImages.Status())
}

// SetProxyImageUpdateMode stores automatic, notify or pinned.
//
//	PUT /api/v1/proxy/image-updates
func (h *Handlers) SetProxyImageUpdateMode(w http.ResponseWriter, r *http.Request) {
	if h.ProxyImages == nil {
		writeError(w, http.StatusServiceUnavailable, "proxy not configured")
		return
	}
	var req struct {
		Mode string `json:"mode"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	mode, ok := proxyimage.ParseMode(req.Mode)
	if !ok {
		writeError(w, http.StatusBadRequest, "mode must be automatic, notify or pinned")
		return
	}
	before := h.ProxyImages.Mode()
	if err := h.ProxyImages.SetMode(r.Context(), mode); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if before != mode {
		h.audit(r, "proxy.settings_update", "", map[string]any{"before": map[string]string{"image_updates": string(before)}, "after": map[string]string{"image_updates": string(mode)}})
	}
	writeJSON(w, http.StatusOK, h.ProxyImages.Status())
}

// CheckProxyImageUpdates fetches and verifies the manifest now; in
// automatic mode it may switch the proxy. A failed check is reported in
// last_error.
//
//	POST /api/v1/proxy/image-updates/check
func (h *Handlers) CheckProxyImageUpdates(w http.ResponseWriter, r *http.Request) {
	if h.ProxyImages == nil {
		writeError(w, http.StatusServiceUnavailable, "proxy not configured")
		return
	}
	st, _ := h.ProxyImages.Check(r.Context())
	writeJSON(w, http.StatusOK, st)
}

// ApplyProxyImageUpdate switches to the offered image now.
//
//	POST /api/v1/proxy/image-updates/apply
func (h *Handlers) ApplyProxyImageUpdate(w http.ResponseWriter, r *http.Request) {
	if h.ProxyImages == nil {
		writeError(w, http.StatusServiceUnavailable, "proxy not configured")
		return
	}
	var req struct {
		Digest string `json:"digest"`
	}
	if err := decodeJSON(r, &req); err != nil || !proxyimage.ValidDigest(req.Digest) {
		writeError(w, http.StatusBadRequest, "digest must be sha256:<64 hex>")
		return
	}
	st, err := h.ProxyImages.Apply(r.Context(), req.Digest, middleware.UserID(r.Context()))
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, st)
	case errors.Is(err, proxy.ErrVersionSwitchFailed), errors.Is(err, proxy.ErrImagePull), errors.Is(err, proxy.ErrHealthCheckTimedOut):
		writeError(w, http.StatusBadGateway, err.Error())
	case errors.Is(err, proxyimage.ErrCustomImage), errors.Is(err, proxyimage.ErrPinned),
		errors.Is(err, proxyimage.ErrNoManifest), errors.Is(err, proxyimage.ErrNotOffered),
		errors.Is(err, proxyimage.ErrSignature), errors.Is(err, proxyimage.ErrInvalidManifest),
		errors.Is(err, proxy.ErrVersionReadOnly), errors.Is(err, proxy.ErrProxyNotRunning),
		errors.Is(err, proxy.ErrAdminSwitchPending), errors.Is(err, proxy.ErrImageMoved):
		writeError(w, http.StatusConflict, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, err.Error())
	}
}
