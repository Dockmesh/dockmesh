//go:build !labkeys

package proxyimage

import (
	"bytes"
	"testing"
)

// TestReleaseBuildsTrustOnlyPublicGood runs in every build without the
// labkeys tag, which is what gets published: no lab hook may be set, and
// the trusted root must be the embedded public-good one.
func TestReleaseBuildsTrustOnlyPublicGood(t *testing.T) {
	t.Setenv("DOCKMESH_LAB_PROXY_TRUSTED_ROOT", "/nonexistent")
	if labTrustedRoot != nil || labChannelURL != nil || labChannel != nil || labAnyRepo {
		t.Fatal("a lab hook is set in a build without the labkeys tag")
	}
	data, lab, err := trustedRootJSON()
	if err != nil {
		t.Fatal(err)
	}
	if lab || !bytes.Equal(data, publicGoodRoot) {
		t.Fatal("trusted root is not the embedded one")
	}
	for _, want := range []string{"https://fulcio.sigstore.dev", "https://rekor.sigstore.dev", "https://ctfe.sigstore.dev/2022"} {
		if !bytes.Contains(publicGoodRoot, []byte(want)) {
			t.Errorf("embedded trusted root lacks %s", want)
		}
	}
	if _, err := DefaultVerifier(); err != nil {
		t.Fatal(err)
	}
}
