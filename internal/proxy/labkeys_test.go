//go:build labkeys

package proxy

import (
	"slices"
	"testing"
)

func TestLabHooksFromEnv(t *testing.T) {
	t.Setenv("DOCKMESH_LAB_PROXY_ACME_DIRECTORY", "https://pebble:14000/dir")
	t.Setenv("DOCKMESH_LAB_PROXY_CA_FILE", "/etc/dockmesh-lab/acme-ca.pem")
	t.Setenv("DOCKMESH_LAB_PROXY_HOSTS", "pebble:10.231.0.4, www.duckdns.org:10.231.0.5")
	if got := (Settings{}).acmeIssuer().CA; got != "https://pebble:14000/dir" {
		t.Errorf("issuer CA %q", got)
	}
	if got := labContainerEnv(); !slices.Equal(got, []string{"SSL_CERT_FILE=" + labCAMount}) {
		t.Errorf("env %v", got)
	}
	if got := labExtraHosts(); !slices.Equal(got, []string{"pebble:10.231.0.4", "www.duckdns.org:10.231.0.5"}) {
		t.Errorf("hosts %v", got)
	}
	for _, bad := range []string{"ca.pem", "/etc/a:b.pem"} {
		t.Setenv("DOCKMESH_LAB_PROXY_CA_FILE", bad)
		if got := labValue(labCAFile); got != "" {
			t.Errorf("CA file %q accepted as %q", bad, got)
		}
	}
}
