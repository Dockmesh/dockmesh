package proxyimage

import (
	"encoding/base64"
	"encoding/hex"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	protobundle "github.com/sigstore/protobuf-specs/gen/pb-go/bundle/v1"
	protocommon "github.com/sigstore/protobuf-specs/gen/pb-go/common/v1"
	protorekor "github.com/sigstore/protobuf-specs/gen/pb-go/rekor/v1"
	"github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/testing/ca"
	"github.com/sigstore/sigstore-go/pkg/tlog"
	"google.golang.org/protobuf/proto"
)

// bundleJSON turns a virtual-Sigstore signature into the bundle file the
// release workflow publishes next to the manifest.
func bundleJSON(t *testing.T, vs *ca.VirtualSigstore, e *ca.TestEntity) []byte {
	t.Helper()
	vc, err := e.VerificationContent()
	if err != nil {
		t.Fatal(err)
	}
	sc, err := e.SignatureContent()
	if err != nil {
		t.Fatal(err)
	}
	ms := sc.MessageSignatureContent()
	entries, err := e.TlogEntries()
	if err != nil {
		t.Fatal(err)
	}
	var tles []*protorekor.TransparencyLogEntry
	for _, en := range entries {
		tle := proto.Clone(en.TransparencyLogEntry()).(*protorekor.TransparencyLogEntry)
		tle.KindVersion = &protorekor.KindVersion{Kind: "hashedrekord", Version: "0.0.1"}
		set, err := vs.RekorSignPayload(tlog.RekorPayload{
			Body:           base64.StdEncoding.EncodeToString(tle.CanonicalizedBody),
			IntegratedTime: tle.IntegratedTime,
			LogIndex:       tle.LogIndex,
			LogID:          hex.EncodeToString(tle.LogId.KeyId),
		})
		if err != nil {
			t.Fatal(err)
		}
		tle.InclusionPromise = &protorekor.InclusionPromise{SignedEntryTimestamp: set}
		tles = append(tles, tle)
	}
	pb := &protobundle.Bundle{
		MediaType: "application/vnd.dev.sigstore.bundle+json;version=0.1",
		VerificationMaterial: &protobundle.VerificationMaterial{
			Content: &protobundle.VerificationMaterial_X509CertificateChain{X509CertificateChain: &protocommon.X509CertificateChain{
				Certificates: []*protocommon.X509Certificate{{RawBytes: vc.Certificate().Raw}},
			}},
			TlogEntries: tles,
		},
		Content: &protobundle.Bundle_MessageSignature{MessageSignature: &protocommon.MessageSignature{
			MessageDigest: &protocommon.HashOutput{Algorithm: protocommon.HashAlgorithm_SHA2_256, Digest: ms.Digest()},
			Signature:     ms.Signature(),
		}},
	}
	b, err := bundle.NewBundle(pb)
	if err != nil {
		t.Fatal(err)
	}
	out, err := b.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func newVirtualSigstore(t *testing.T) *ca.VirtualSigstore {
	t.Helper()
	vs, err := ca.NewVirtualSigstore()
	if err != nil {
		t.Fatal(err)
	}
	return vs
}

func sign(t *testing.T, vs *ca.VirtualSigstore, identity, issuer string, data []byte) []byte {
	t.Helper()
	e, err := vs.Sign(identity, issuer, data)
	if err != nil {
		t.Fatal(err)
	}
	return bundleJSON(t, vs, e)
}

var testManifest = []byte(`{"schema_version":1,"serial":1797638400}`)

func TestVerifyAcceptsReleaseIdentity(t *testing.T) {
	vs := newVirtualSigstore(t)
	v, err := NewVerifier(vs, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := v.Verify(testManifest, sign(t, vs, SignerIdentity, SignerIssuer, testManifest)); err != nil {
		t.Fatalf("release identity refused: %v", err)
	}
}

func TestVerifyRefusesOtherIdentities(t *testing.T) {
	vs := newVirtualSigstore(t)
	v, err := NewVerifier(vs, false)
	if err != nil {
		t.Fatal(err)
	}
	const gh = "https://github.com/"
	for _, tc := range []struct{ name, identity, issuer string }{
		{"other repository", gh + "evil/caddy/.github/workflows/release.yml@refs/heads/main", SignerIssuer},
		{"repository with the same prefix", gh + "Dockmesh/caddy-fork/.github/workflows/release.yml@refs/heads/main", SignerIssuer},
		{"other owner case", gh + "dockmesh/caddy/.github/workflows/release.yml@refs/heads/main", SignerIssuer},
		{"other workflow", gh + "Dockmesh/caddy/.github/workflows/ci.yml@refs/heads/main", SignerIssuer},
		{"pull request ref", gh + "Dockmesh/caddy/.github/workflows/release.yml@refs/pull/1/merge", SignerIssuer},
		{"other branch", gh + "Dockmesh/caddy/.github/workflows/release.yml@refs/heads/main-test", SignerIssuer},
		{"tag ref", gh + "Dockmesh/caddy/.github/workflows/release.yml@refs/tags/v2.11.9", SignerIssuer},
		{"reusable workflow in another repo", gh + "evil/x/.github/workflows/release.yml@refs/heads/main", SignerIssuer},
		{"other issuer", SignerIdentity, "https://accounts.google.com"},
		{"issuer with a suffix", SignerIdentity, SignerIssuer + ".evil.example"},
		{"email identity", "release@dockmesh.dev", SignerIssuer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := v.Verify(testManifest, sign(t, vs, tc.identity, tc.issuer, testManifest))
			if !errors.Is(err, ErrSignature) {
				t.Fatalf("got %v, want ErrSignature", err)
			}
		})
	}
}

func TestVerifyRefusesChangedOrForeignSignatures(t *testing.T) {
	vs := newVirtualSigstore(t)
	v, err := NewVerifier(vs, false)
	if err != nil {
		t.Fatal(err)
	}
	good := sign(t, vs, SignerIdentity, SignerIssuer, testManifest)
	other := newVirtualSigstore(t)
	envelope, err := vs.Attest(SignerIdentity, SignerIssuer, testManifest)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		manifest []byte
		bundle   []byte
	}{
		{"changed serial", []byte(`{"schema_version":1,"serial":1797638401}`), good},
		{"untrusted Sigstore instance", testManifest, sign(t, other, SignerIdentity, SignerIssuer, testManifest)},
		{"empty bundle", testManifest, []byte(`{}`)},
		{"not JSON", testManifest, []byte("not a bundle")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := v.Verify(tc.manifest, tc.bundle); !errors.Is(err, ErrSignature) {
				t.Fatalf("got %v, want ErrSignature", err)
			}
		})
	}
	t.Run("DSSE envelope", func(t *testing.T) {
		if err := v.verifyEntity(envelope, testManifest); !errors.Is(err, ErrSignature) {
			t.Fatalf("got %v, want ErrSignature", err)
		}
	})
}

// A signature from a test Sigstore never verifies against the embedded
// public-good root, whatever identity it names.
func TestDefaultVerifierRefusesTestSigstore(t *testing.T) {
	v, err := NewVerifierFromRoot(publicGoodRoot, true)
	if err != nil {
		t.Fatal(err)
	}
	vs := newVirtualSigstore(t)
	if err := v.Verify(testManifest, sign(t, vs, SignerIdentity, SignerIssuer, testManifest)); !errors.Is(err, ErrSignature) {
		t.Fatalf("got %v, want ErrSignature", err)
	}
}

// Fulcio certificates carry a CT log timestamp; the real root requires it.
func TestVerifyRequiresSCT(t *testing.T) {
	vs := newVirtualSigstore(t)
	v, err := NewVerifier(vs, true)
	if err != nil {
		t.Fatal(err)
	}
	err = v.Verify(testManifest, sign(t, vs, SignerIdentity, SignerIssuer, testManifest))
	if !errors.Is(err, ErrSignature) || !strings.Contains(err.Error(), "certificate timestamp") {
		t.Fatalf("got %v, want an SCT error", err)
	}
}

// The published manifest and its signature verify against the embedded
// root, so a change to the trust policy can't cut installs off updates.
func TestVerifyPublishedChannel(t *testing.T) {
	manifest, err := os.ReadFile("testdata/channel.json")
	if err != nil {
		t.Fatal(err)
	}
	bundle, err := os.ReadFile("testdata/channel.json.sigstore.json")
	if err != nil {
		t.Fatal(err)
	}
	v, err := NewVerifierFromRoot(publicGoodRoot, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := v.Verify(manifest, bundle); err != nil {
		t.Fatalf("published manifest: %v", err)
	}
	changed := slices.Clone(manifest)
	changed[len(changed)/2] ^= 1
	if err := v.Verify(changed, bundle); !errors.Is(err, ErrSignature) {
		t.Fatalf("changed manifest: got %v, want ErrSignature", err)
	}
}
