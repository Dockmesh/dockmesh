//go:build labkeys

package proxy

import (
	"os"
	"strings"
)

func init() {
	labACMEDirectory = func() string { return os.Getenv("DOCKMESH_LAB_PROXY_ACME_DIRECTORY") }
	labCAFile = func() string { return os.Getenv("DOCKMESH_LAB_PROXY_CA_FILE") }
	labHosts = func() []string {
		return strings.Fields(strings.ReplaceAll(os.Getenv("DOCKMESH_LAB_PROXY_HOSTS"), ",", " "))
	}
}
