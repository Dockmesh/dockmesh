//go:build labkeys

package proxy

import (
	"os"
	"path/filepath"
	"strings"
)

func init() {
	labACMEDirectory = func() string { return os.Getenv("DOCKMESH_LAB_PROXY_ACME_DIRECTORY") }
	labCAFile = func() string {
		// A relative path would become a named volume, a colon would split the bind.
		if p := os.Getenv("DOCKMESH_LAB_PROXY_CA_FILE"); filepath.IsAbs(p) && !strings.Contains(p, ":") {
			return p
		}
		return ""
	}
	labHosts = func() []string {
		return strings.Fields(strings.ReplaceAll(os.Getenv("DOCKMESH_LAB_PROXY_HOSTS"), ",", " "))
	}
}
