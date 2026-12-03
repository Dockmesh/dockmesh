package saml

import (
	"errors"

	crewjam "github.com/crewjam/saml"
)

// Refusal codes the sign-in page has a message for.
const (
	RefusedIncomplete = "saml_incomplete"
	RefusedTime       = "saml_time"
	RefusedSettings   = "saml_settings"
	RefusedByIdP      = "saml_idp_refused"
	RefusedUsed       = "saml_used"
	RefusedBusy       = "saml_busy"
	RefusedInvalid    = "saml_invalid"
)

// RefusalCode names why HandleACS refused the IdP's response, or is empty
// for other sign-in errors. Failures to decrypt, parse or verify share one
// code: telling them apart would let a sender probe CBC ciphertexts.
func RefusalCode(err error) string {
	var status crewjam.ErrBadStatus
	switch {
	case errors.Is(err, ErrBusy):
		return RefusedBusy
	case errors.Is(err, ErrRequestUsed):
		return RefusedUsed
	case !errors.Is(err, ErrInvalidAssertion) && !errors.Is(err, ErrLoginFailed):
		return ""
	case errors.Is(err, errEncrypted), errors.Is(err, crewjam.ErrDecryptionFailed), errors.Is(err, crewjam.ErrInvalidSignature), errors.Is(err, crewjam.ErrMalformedMessage):
		return RefusedInvalid
	case errors.As(err, &status):
		return RefusedByIdP
	case errors.Is(err, crewjam.ErrMissingElement):
		return RefusedIncomplete
	case errors.Is(err, crewjam.ErrExpired), errors.Is(err, crewjam.ErrNotYetValid):
		return RefusedTime
	case errors.Is(err, crewjam.ErrRequestIDMismatch):
		return RefusedUsed
	case errors.Is(err, crewjam.ErrAudienceMismatch), errors.Is(err, crewjam.ErrIssuerMismatch), errors.Is(err, crewjam.ErrDestinationMismatch):
		return RefusedSettings
	}
	return RefusedInvalid
}

const maxRefusalReason = 300

// RefusalReason is the detail for the audit log. crewjam keeps it out of
// Error(), and it must not reach the browser.
func RefusalReason(err error) string {
	reason := err.Error()
	var resp *crewjam.InvalidResponseError
	if errors.As(err, &resp) && resp.PrivateErr != nil {
		reason = resp.PrivateErr.Error()
	}
	if runes := []rune(reason); len(runes) > maxRefusalReason {
		reason = string(runes[:maxRefusalReason])
	}
	return reason
}
