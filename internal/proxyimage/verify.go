package proxyimage

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"

	"github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/verify"
)

// The only identity whose manifests are trusted: the release workflow of
// Dockmesh/caddy on main, as GitHub's OIDC issuer vouches for it.
const (
	SignerIdentity = "https://github.com/Dockmesh/caddy/.github/workflows/release.yml@refs/heads/main"
	SignerIssuer   = "https://token.actions.githubusercontent.com"
)

// publicGoodRoot is Sigstore's public-good trusted root (Fulcio CAs,
// Rekor and CT log keys, timestamp authority), refreshed with Dockmesh
// releases so verification needs no Sigstore service at runtime.
//
//go:embed trusted_root.json
var publicGoodRoot []byte

var ErrSignature = errors.New("channel manifest signature does not verify")

// Verifier checks a manifest against its Sigstore bundle.
type Verifier struct {
	sev      *verify.Verifier
	identity verify.CertificateIdentity
}

// NewVerifier trusts tm and the release identity above. Every bundle must
// carry a transparency log entry and a time the log or a timestamp
// authority observed, so a certificate is only accepted for signatures
// made while it was valid. With requireSCT the certificate must also
// carry a CT log timestamp, as every Fulcio certificate does; only test
// Sigstore instances, which can't issue one, go without.
func NewVerifier(tm root.TrustedMaterial, requireSCT bool) (*Verifier, error) {
	opts := []verify.VerifierOption{verify.WithTransparencyLog(1), verify.WithObserverTimestamps(1)}
	if requireSCT {
		opts = append(opts, verify.WithSignedCertificateTimestamps(1))
	}
	sev, err := verify.NewVerifier(tm, opts...)
	if err != nil {
		return nil, err
	}
	id, err := verify.NewShortCertificateIdentity(SignerIssuer, "", SignerIdentity, "")
	if err != nil {
		return nil, err
	}
	return &Verifier{sev: sev, identity: id}, nil
}

// DefaultVerifier trusts the embedded public-good root, or in lab builds
// the test root named by the lab override.
func DefaultVerifier() (*Verifier, error) {
	data, lab, err := trustedRootJSON()
	if err != nil {
		return nil, err
	}
	return NewVerifierFromRoot(data, !lab)
}

// NewVerifierFromRoot trusts the Sigstore trusted root in rootJSON.
func NewVerifierFromRoot(rootJSON []byte, requireSCT bool) (*Verifier, error) {
	tr, err := root.NewTrustedRootFromJSON(rootJSON)
	if err != nil {
		return nil, fmt.Errorf("trusted root: %w", err)
	}
	return NewVerifier(tr, requireSCT)
}

// Verify checks that bundleJSON is a valid signature over manifest by the
// release identity. It says nothing about the manifest's content.
func (v *Verifier) Verify(manifest, bundleJSON []byte) error {
	var b bundle.Bundle
	if err := b.UnmarshalJSON(bundleJSON); err != nil {
		return fmt.Errorf("%w: bundle: %w", ErrSignature, err)
	}
	return v.verifyEntity(&b, manifest)
}

func (v *Verifier) verifyEntity(e verify.SignedEntity, manifest []byte) error {
	sc, err := e.SignatureContent()
	if err != nil {
		return fmt.Errorf("%w: %w", ErrSignature, err)
	}
	// A DSSE envelope signs its own payload, not the manifest bytes.
	if sc.MessageSignatureContent() == nil {
		return fmt.Errorf("%w: not a message signature", ErrSignature)
	}
	policy := verify.NewPolicy(verify.WithArtifact(bytes.NewReader(manifest)), verify.WithCertificateIdentity(v.identity))
	if _, err := v.sev.Verify(e, policy); err != nil {
		return fmt.Errorf("%w: %w", ErrSignature, err)
	}
	return nil
}
