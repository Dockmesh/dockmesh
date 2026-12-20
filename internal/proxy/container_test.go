package proxy

import (
	"archive/tar"
	"io"
	"net/netip"
	"testing"

	"github.com/moby/moby/api/types/container"
)

func managedContainer(s *Service, imageID string) *container.InspectResponse {
	return &container.InspectResponse{
		Image: imageID,
		HostConfig: &container.HostConfig{
			NetworkMode: proxyNetworkMode,
			Binds:       s.proxyBinds(),
			DNS:         []netip.Addr{},
		},
		Config: &container.Config{
			Cmd: append([]string(nil), proxyCmd...),
			// What Docker reports for a container of the official image created without env.
			Env: []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "CADDY_VERSION=v2.11.7",
				"XDG_CONFIG_HOME=/config", "XDG_DATA_HOME=/data"},
			Labels: map[string]string{specLabel: s.specHash(), "dockmesh.component": "proxy", adminIDLabel: "dockmesh-admin-0123456789abcdef0123456789abcdef"},
		},
	}
}

func TestMatchesSpec(t *testing.T) {
	s := NewService(nil, nil, false)
	s.SetAdminSocketDir(t.TempDir())
	const img = "sha256:caddy"
	if !s.matchesSpec(managedContainer(s, img), s.currentImage(), img) {
		t.Fatal("managed container rejected")
	}
	tamper := []struct {
		name string
		mod  func(*container.InspectResponse)
	}{
		{"other image", func(c *container.InspectResponse) { c.Image = "sha256:evil" }},
		{"privileged", func(c *container.InspectResponse) { c.HostConfig.Privileged = true }},
		{"cap add", func(c *container.InspectResponse) { c.HostConfig.CapAdd = []string{"SYS_ADMIN"} }},
		{"no socket bind", func(c *container.InspectResponse) { c.HostConfig.Binds = append([]string(nil), proxyVolumes...) }},
		{"extra bind", func(c *container.InspectResponse) { c.HostConfig.Binds = append(c.HostConfig.Binds, "/:/host") }},
		{"entrypoint", func(c *container.InspectResponse) { c.Config.Entrypoint = []string{"/evil"} }},
		{"cmd", func(c *container.InspectResponse) { c.Config.Cmd = []string{"caddy", "run"} }},
		{"bridge", func(c *container.InspectResponse) { c.HostConfig.NetworkMode = "bridge" }},
		{"no label", func(c *container.InspectResponse) { delete(c.Config.Labels, specLabel) }},
		{"no admin id", func(c *container.InspectResponse) { delete(c.Config.Labels, adminIDLabel) }},
		{"bad admin id", func(c *container.InspectResponse) { c.Config.Labels[adminIDLabel] = "dockmesh-admin-x" }},
		{"extra hosts", func(c *container.InspectResponse) {
			c.HostConfig.ExtraHosts = []string{"acme-v02.api.letsencrypt.org:192.0.2.1"}
		}},
		{"dns", func(c *container.InspectResponse) { c.HostConfig.DNS = []netip.Addr{netip.MustParseAddr("192.0.2.53")} }},
		{"own CA bundle", func(c *container.InspectResponse) { c.Config.Env = []string{"SSL_CERT_FILE=/data/ca.pem"} }},
		{"outbound proxy", func(c *container.InspectResponse) { c.Config.Env = []string{"HTTPS_PROXY=http://192.0.2.1:3128"} }},
		{"preload", func(c *container.InspectResponse) { c.Config.Env = []string{"LD_PRELOAD=/data/x.so"} }},
	}
	for _, tt := range tamper {
		c := managedContainer(s, img)
		tt.mod(c)
		if s.matchesSpec(c, s.currentImage(), img) {
			t.Errorf("%s: tampered container kept", tt.name)
		}
	}
}

func TestTarFilesCreatesParentDirs(t *testing.T) {
	r, err := tarFiles(map[string][]byte{"caddy.json": []byte("a"), "caddy/autosave.json": []byte("b")})
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(r)
	var names []string
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, h.Name)
	}
	want := []string{"caddy.json", "caddy/", "caddy/autosave.json"}
	if len(names) != len(want) {
		t.Fatalf("entries = %v", names)
	}
	for i := range want {
		if names[i] != want[i] {
			t.Fatalf("entries = %v, want %v", names, want)
		}
	}
}
