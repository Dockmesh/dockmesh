package proxyimage

import "os"

// Lab hooks, set only by lab builds (build tag labkeys): another trusted
// root and manifest location for test-signed manifests, the canary
// channel, and images from a local registry.
var (
	labTrustedRoot func() string
	labChannelURL  func() string
	labChannel     func() string
	labAnyRepo     bool
)

// trustedRootJSON returns the root to trust; lab is set when it is a lab
// test root.
func trustedRootJSON() (data []byte, lab bool, err error) {
	if labTrustedRoot != nil {
		if p := labTrustedRoot(); p != "" {
			data, err = os.ReadFile(p)
			return data, true, err
		}
	}
	return publicGoodRoot, false, nil
}
