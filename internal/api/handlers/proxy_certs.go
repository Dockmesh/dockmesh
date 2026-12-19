package handlers

import (
	"errors"
	"net/http"

	"github.com/dockmesh/dockmesh/internal/proxy"
)

// maxCertBody bounds an upload: a certificate chain and a key in PEM.
const maxCertBody = 256 << 10

// ListProxyCertificates returns the uploaded certificates without their
// private keys.
//
//	GET /api/v1/proxy/certificates
func (h *Handlers) ListProxyCertificates(w http.ResponseWriter, r *http.Request) {
	if h.Proxy == nil {
		writeError(w, http.StatusServiceUnavailable, "proxy not configured")
		return
	}
	out, err := h.Proxy.ListOwnCerts(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"certificates": out})
}

// CreateProxyCertificate stores an uploaded certificate and its key.
//
//	POST /api/v1/proxy/certificates
func (h *Handlers) CreateProxyCertificate(w http.ResponseWriter, r *http.Request) {
	if h.Proxy == nil {
		writeError(w, http.StatusServiceUnavailable, "proxy not configured")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxCertBody)
	var in proxy.OwnCertInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	c, err := h.Proxy.CreateOwnCert(r.Context(), in, h.actorName(r))
	if err != nil {
		writeCertError(w, err)
		return
	}
	h.auditDetached(r, "proxy.certificate_create", c.Name, certAuditDetails(c, true))
	writeJSON(w, http.StatusCreated, c)
}

// UpdateProxyCertificate renames or replaces an uploaded certificate.
//
//	PUT /api/v1/proxy/certificates/{id}
func (h *Handlers) UpdateProxyCertificate(w http.ResponseWriter, r *http.Request) {
	if h.Proxy == nil {
		writeError(w, http.StatusServiceUnavailable, "proxy not configured")
		return
	}
	id, ok := proxyIDParam(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxCertBody)
	var in proxy.OwnCertInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	c, err := h.Proxy.UpdateOwnCert(r.Context(), id, in, h.actorName(r))
	if err != nil {
		writeCertError(w, err)
		return
	}
	h.auditDetached(r, "proxy.certificate_update", c.Name, certAuditDetails(c, in.PrivateKey != ""))
	writeJSON(w, http.StatusOK, c)
}

// DeleteProxyCertificate removes an uploaded certificate no route uses.
//
//	DELETE /api/v1/proxy/certificates/{id}
func (h *Handlers) DeleteProxyCertificate(w http.ResponseWriter, r *http.Request) {
	if h.Proxy == nil {
		writeError(w, http.StatusServiceUnavailable, "proxy not configured")
		return
	}
	id, ok := proxyIDParam(w, r)
	if !ok {
		return
	}
	c, err := h.Proxy.DeleteOwnCert(r.Context(), id)
	if err != nil {
		writeCertError(w, err)
		return
	}
	h.auditDetached(r, "proxy.certificate_delete", c.Name, map[string]any{"id": c.ID, "fingerprint": c.Fingerprint})
	w.WriteHeader(http.StatusNoContent)
}

// certAuditDetails describe the certificate, never its key.
func certAuditDetails(c *proxy.OwnCert, keyReplaced bool) map[string]any {
	return map[string]any{
		"id": c.ID, "domains": c.Domains, "issuer": c.Issuer, "not_after": c.NotAfter, "fingerprint": c.Fingerprint,
		"key_replaced": keyReplaced, "proxy_restarted": c.MountChanged,
	}
}

func writeCertError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, proxy.ErrOwnCertNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, proxy.ErrOwnCertInUse), errors.Is(err, proxy.ErrOwnCertName):
		writeError(w, http.StatusConflict, err.Error())
	default:
		writeDNSProviderError(w, err)
	}
}
