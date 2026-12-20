//go:build !labkeys

package proxy

import "testing"

func TestReleaseBuildHasNoLabHooks(t *testing.T) {
	t.Setenv("DOCKMESH_LAB_PROXY_ACME_DIRECTORY", "https://pebble:14000/dir")
	t.Setenv("DOCKMESH_LAB_PROXY_CA_FILE", "/etc/dockmesh-lab/acme-ca.pem")
	t.Setenv("DOCKMESH_LAB_PROXY_HOSTS", "pebble:10.231.0.4")
	if labACMEDirectory != nil || labCAFile != nil || labHosts != nil {
		t.Fatal("a release build sets a proxy lab hook")
	}
	if got := (Settings{ACMECA: "zerossl"}).acmeIssuer().CA; got != acmeDirectories["zerossl"] {
		t.Errorf("issuer CA %q", got)
	}
	if env, hosts := labContainerEnv(), labExtraHosts(); env != nil || hosts != nil {
		t.Errorf("env %v, hosts %v", env, hosts)
	}
}
