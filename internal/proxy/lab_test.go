package proxy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"
)

func setLabHooks(t *testing.T, dir, ca string, hosts []string) {
	t.Helper()
	dir0, ca0, hosts0 := labACMEDirectory, labCAFile, labHosts
	t.Cleanup(func() { labACMEDirectory, labCAFile, labHosts = dir0, ca0, hosts0 })
	labACMEDirectory = func() string { return dir }
	labCAFile = func() string { return ca }
	labHosts = func() []string { return hosts }
}

func mountsLabCA(bind string) bool { return strings.Contains(bind, ":"+labCAMount+":") }

func TestLabHooksUnsetKeepSpec(t *testing.T) {
	setLabHooks(t, "", "", nil)
	s := NewService(nil, nil, false)
	s.SetAdminSocketDir(t.TempDir())
	img := s.currentImage()

	// The hash of a build without lab hooks, as every release computes it:
	// a different value would recreate every user's proxy container.
	h := sha256.New()
	for _, part := range [][]string{{img}, proxyCmd, s.proxyBindsFor(img), {proxyNetworkMode, proxyRestartPolicy}} {
		for _, p := range part {
			h.Write([]byte(p))
			h.Write([]byte{0})
		}
	}
	if got, want := s.specHashFor(img), hex.EncodeToString(h.Sum(nil))[:16]; got != want {
		t.Fatalf("spec hash %s, want %s", got, want)
	}
	if binds := s.proxyBindsFor(img); slices.ContainsFunc(binds, mountsLabCA) {
		t.Fatalf("binds %v carry the lab CA", binds)
	}
	for _, ca := range []string{"", "letsencrypt_staging", "zerossl"} {
		if got := (Settings{ACMECA: ca}).acmeIssuer().CA; got != acmeDirectories[ca] {
			t.Errorf("CA %q: issuer CA %q", ca, got)
		}
	}
	f := &fakeDocker{}
	if _, _, err := s.createContainer(context.Background(), f, img, ProxyContainerName); err != nil {
		t.Fatal(err)
	}
	if o := f.created[0]; len(o.Config.Env) != 0 || len(o.HostConfig.ExtraHosts) != 0 {
		t.Fatalf("env %v, extra hosts %v", o.Config.Env, o.HostConfig.ExtraHosts)
	}
}

func TestLabHooksSet(t *testing.T) {
	setLabHooks(t, "", "", nil)
	s := NewService(nil, nil, false)
	s.SetAdminSocketDir(t.TempDir())
	img := s.currentImage()
	plain := s.specHashFor(img)

	tests := []struct {
		name     string
		dir, ca  string
		hosts    []string
		wantCA   string
		wantBind string
		wantEnv  []string
	}{
		{name: "directory only", dir: "https://pebble:14000/dir", wantCA: "https://pebble:14000/dir"},
		{name: "ca and hosts", dir: "https://pebble:14000/dir", ca: "/etc/dockmesh-lab/acme-ca.pem",
			hosts: []string{"pebble:10.231.0.4", "www.duckdns.org:10.231.0.5"}, wantCA: "https://pebble:14000/dir",
			wantBind: "/etc/dockmesh-lab/acme-ca.pem:" + labCAMount + ":ro,z", wantEnv: []string{"SSL_CERT_FILE=" + labCAMount}},
		{name: "hosts only", hosts: []string{"pebble:10.231.0.4"}, wantCA: acmeDirectories["zerossl"]},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			setLabHooks(t, tc.dir, tc.ca, tc.hosts)
			g := Settings{ACMECA: "zerossl", ACMEEmail: "ops@example.com"}
			if got := g.acmeIssuer().CA; got != tc.wantCA {
				t.Errorf("issuer CA %q, want %q", got, tc.wantCA)
			}
			if got := (dnsIssuer{provider: "duckdns"}).acmeIssuer(g).CA; got != tc.wantCA {
				t.Errorf("DNS issuer CA %q, want %q", got, tc.wantCA)
			}
			binds := s.proxyBindsFor(img)
			if tc.wantBind != "" && !slices.Contains(binds, tc.wantBind) {
				t.Errorf("binds %v miss %q", binds, tc.wantBind)
			}
			if tc.wantBind == "" && slices.ContainsFunc(binds, mountsLabCA) {
				t.Errorf("binds %v carry the lab CA", binds)
			}
			changesContainer := tc.ca != "" || len(tc.hosts) > 0
			if got := s.specHashFor(img) != plain; got != changesContainer {
				t.Errorf("spec hash changed = %v, want %v", got, changesContainer)
			}
			f := &fakeDocker{}
			if _, _, err := s.createContainer(context.Background(), f, img, ProxyContainerName); err != nil {
				t.Fatal(err)
			}
			o := f.created[0]
			if !slices.Equal(o.Config.Env, tc.wantEnv) || !slices.Equal(o.HostConfig.ExtraHosts, tc.hosts) {
				t.Errorf("env %v, extra hosts %v", o.Config.Env, o.HostConfig.ExtraHosts)
			}
			if !slices.Equal(o.HostConfig.Binds, binds) || o.Config.Labels[specLabel] != s.specHashFor(img) {
				t.Errorf("created container: binds %v, spec %s", o.HostConfig.Binds, o.Config.Labels[specLabel])
			}
			c := &container.InspectResponse{Image: "sha256:caddy", Config: o.Config, HostConfig: o.HostConfig}
			if !s.matchesSpec(c, img, "sha256:caddy") {
				t.Error("the container just created doesn't match the spec")
			}
		})
	}
}
