//go:build labkeys

package proxyimage

import "os"

func init() {
	labTrustedRoot = func() string { return os.Getenv("DOCKMESH_LAB_PROXY_TRUSTED_ROOT") }
	labChannelURL = func() string { return os.Getenv("DOCKMESH_LAB_PROXY_CHANNEL_URL") }
	labChannel = func() string { return os.Getenv("DOCKMESH_LAB_PROXY_CHANNEL") }
	labAnyRepo = true
}
