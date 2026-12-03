package handlers

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/auth"
	"github.com/dockmesh/dockmesh/internal/clientip"
	"github.com/go-chi/chi/v5"
)

type mfaVerifyRequest struct {
	MFAToken string `json:"mfa_token"`
	Code     string `json:"code"`
}

type mfaCodeRequest struct {
	Code string `json:"code"`
}

// LoginMFA completes a two-step login by verifying a TOTP/recovery code.
func (h *Handlers) LoginMFA(w http.ResponseWriter, r *http.Request) {
	limitBody(w, r)
	var req mfaVerifyRequest
	if err := decodeJSON(r, &req); err != nil || req.MFAToken == "" || req.Code == "" {
		writeError(w, http.StatusBadRequest, "mfa_token and code required")
		return
	}
	// The per-account limit and lockout are applied in VerifyLoginMFA,
	// shared with wrong passwords.
	ip := clientIP(r)
	key := clientip.LimitKey(ip)
	ipTicket, ok := acquireIP(w, h.mfaLimiter, key, "too many attempts")
	if !ok {
		return
	}
	res, err := h.Auth.VerifyLoginMFA(r.Context(), req.MFAToken, req.Code, r.UserAgent(), ip)
	h.settleIP(r, h.mfaLimiter, ipTicket, key, "mfa", errors.Is(err, auth.ErrInvalidCredentials))
	ctx := context.WithoutCancel(r.Context())
	var rateErr *auth.RateLimitError
	if errors.As(err, &rateErr) {
		writeTooMany(w, "too many attempts", time.Until(rateErr.Until))
		return
	}
	var lockErr *auth.LockoutError
	if errors.As(err, &lockErr) {
		writeLocked(w, lockErr.Until)
		return
	}
	if errors.Is(err, auth.ErrInvalidCredentials) {
		h.auditAccountBlocks(r, err, "mfa")
		if h.Audit != nil {
			// Only a verified challenge names the account; a forged token
			// draws from the IP and global budgets alone.
			failure := audit.LoginFailure{IP: key, Reason: audit.LoginReasonMFAToken}
			var codeErr *auth.MFACodeError
			if errors.As(err, &codeErr) {
				failure = audit.LoginFailure{IP: key, Account: codeErr.Username, Reason: audit.LoginReasonMFA}
			}
			h.Audit.WriteLoginFailed(ctx, failure, "mfa", map[string]string{"ip": ip})
		}
		writeError(w, http.StatusUnauthorized, "invalid code")
		return
	}
	if err != nil {
		slog.Error("auth: mfa", "err", err)
		writeError(w, http.StatusInternalServerError, "mfa failed")
		return
	}
	if h.Audit != nil && res.User != nil {
		h.Audit.Write(ctx, res.User.ID, audit.ActionLogin, res.User.Username, map[string]string{"mfa": "true"})
	}
	writeLogin(w, http.StatusOK, res)
}

// MFAEnrollStart begins enrollment for the current user and returns the
// QR code + secret. The secret is not yet active until MFAEnrollVerify.
func (h *Handlers) MFAEnrollStart(w http.ResponseWriter, r *http.Request) {
	uid := middleware.UserID(r.Context())
	if uid == "" {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	enroll, err := h.Auth.StartTOTPEnrollment(r.Context(), uid)
	if errors.Is(err, auth.ErrMFAAlreadyEnrolled) {
		writeError(w, http.StatusConflict, "mfa already enrolled")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, enroll)
}

// MFAEnrollVerify finalizes enrollment by validating the first code and
// returns the one-time recovery codes (only once — client must save them).
func (h *Handlers) MFAEnrollVerify(w http.ResponseWriter, r *http.Request) {
	uid := middleware.UserID(r.Context())
	if uid == "" {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var req mfaCodeRequest
	if err := decodeJSON(r, &req); err != nil || req.Code == "" {
		writeError(w, http.StatusBadRequest, "code required")
		return
	}
	codes, err := h.Auth.VerifyTOTPEnrollment(r.Context(), uid, req.Code)
	switch {
	case errors.Is(err, auth.ErrMFANotEnrolled):
		writeError(w, http.StatusBadRequest, "enroll first")
		return
	case errors.Is(err, auth.ErrMFAAlreadyEnrolled):
		writeError(w, http.StatusConflict, "already verified")
		return
	case errors.Is(err, auth.ErrMFAInvalidCode):
		writeError(w, http.StatusUnauthorized, "invalid code")
		return
	case err != nil:
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	h.audit(r, "user.mfa_enroll", uid, nil)
	writeJSON(w, http.StatusOK, map[string]any{"recovery_codes": codes})
}

// MFADisable clears MFA for the current user after checking a TOTP or
// recovery code.
//
//	DELETE /api/v1/mfa  {"code": "123456"}
func (h *Handlers) MFADisable(w http.ResponseWriter, r *http.Request) {
	uid := middleware.UserID(r.Context())
	if uid == "" {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	limitKey := "mfa-disable:" + uid
	if h.mfaDisableLimiter != nil {
		if ok, retry := h.mfaDisableLimiter.Check(limitKey); !ok {
			writeRetryAfter(w, retry)
			writeError(w, http.StatusTooManyRequests, "too many wrong codes, try again later")
			return
		}
	}
	var req struct {
		Code string `json:"code"`
	}
	_ = decodeJSON(r, &req)
	err := h.Auth.DisableTOTPWithCode(r.Context(), uid, req.Code)
	switch {
	case errors.Is(err, auth.ErrMFAInvalidCode):
		if h.mfaDisableLimiter != nil {
			h.mfaDisableLimiter.Fail(limitKey)
		}
		h.audit(r, "user.mfa_disable_failed", uid, nil)
		// 400, not 401: the session is fine, and a 401 makes clients
		// refresh and resend the same wrong code.
		writeError(w, http.StatusBadRequest, "invalid code")
		return
	case err != nil:
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	h.audit(r, "user.mfa_disable", uid, nil)
	w.WriteHeader(http.StatusNoContent)
}

// MFAReset (admin only) clears MFA for any user.
func (h *Handlers) MFAReset(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if id == middleware.UserID(r.Context()) {
		writeError(w, http.StatusBadRequest, "use DELETE /api/v1/mfa with a code to turn off your own 2FA")
		return
	}
	if !h.requireManageUser(w, r, id) {
		return
	}
	if err := h.Auth.DisableTOTP(r.Context(), id); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	h.audit(r, "user.mfa_reset", id, nil)
	w.WriteHeader(http.StatusNoContent)
}
