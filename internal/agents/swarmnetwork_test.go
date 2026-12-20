package agents

import (
	"errors"
	"strings"
	"testing"
)

func TestSwarmNetworkCreateValidate(t *testing.T) {
	marker := map[string]string{LabelDockmeshNetwork: "u1"}
	with := func(k, v string) map[string]string {
		return map[string]string{LabelDockmeshNetwork: "u1", k: v}
	}
	many := map[string]string{LabelDockmeshNetwork: "u1"}
	for i := range MaxNetworkLabels {
		many["k"+strings.Repeat("x", i)] = "v"
	}
	for _, tc := range []struct {
		name string
		req  SwarmNetworkCreateReq
		ok   bool
	}{
		{"plain", SwarmNetworkCreateReq{Name: "shared", Labels: marker}, true},
		{"all fields", SwarmNetworkCreateReq{Name: "web.net-1", Attachable: true, Internal: true, Encrypted: true, Subnet: "10.9.0.0/16", Gateway: "10.9.0.1", Labels: with("team", "web")}, true},
		{"empty name", SwarmNetworkCreateReq{Labels: marker}, false},
		{"leading dash", SwarmNetworkCreateReq{Name: "-x", Labels: marker}, false},
		{"slash", SwarmNetworkCreateReq{Name: "a/b", Labels: marker}, false},
		{"ingress", SwarmNetworkCreateReq{Name: "ingress", Labels: marker}, false},
		{"gwbridge", SwarmNetworkCreateReq{Name: "docker_gwbridge", Labels: marker}, false},
		{"bridge", SwarmNetworkCreateReq{Name: "Bridge", Labels: marker}, false},
		{"host", SwarmNetworkCreateReq{Name: "host", Labels: marker}, false},
		{"none", SwarmNetworkCreateReq{Name: "none", Labels: marker}, false},
		{"dockmesh prefix", SwarmNetworkCreateReq{Name: "DockMesh-net", Labels: marker}, false},
		{"no marker", SwarmNetworkCreateReq{Name: "shared"}, false},
		{"stack label", SwarmNetworkCreateReq{Name: "shared", Labels: with(LabelStackNamespace, "app")}, false},
		{"dockmesh label", SwarmNetworkCreateReq{Name: "shared", Labels: with(LabelDockmeshStack, "app")}, false},
		{"compose label", SwarmNetworkCreateReq{Name: "shared", Labels: with("com.docker.compose.project", "app")}, false},
		{"label with =", SwarmNetworkCreateReq{Name: "shared", Labels: with("a=b", "x")}, false},
		{"too many labels", SwarmNetworkCreateReq{Name: "shared", Labels: many}, false},
		{"long value", SwarmNetworkCreateReq{Name: "shared", Labels: with("k", strings.Repeat("v", 257))}, false},
		{"ipv6 subnet", SwarmNetworkCreateReq{Name: "shared", Subnet: "fd00::/64", Labels: marker}, false},
		{"host bits", SwarmNetworkCreateReq{Name: "shared", Subnet: "10.9.0.1/16", Labels: marker}, false},
		{"too wide", SwarmNetworkCreateReq{Name: "shared", Subnet: "10.0.0.0/7", Labels: marker}, false},
		{"too narrow", SwarmNetworkCreateReq{Name: "shared", Subnet: "10.0.0.0/30", Labels: marker}, false},
		{"gateway without subnet", SwarmNetworkCreateReq{Name: "shared", Gateway: "10.0.0.1", Labels: marker}, false},
		{"gateway outside", SwarmNetworkCreateReq{Name: "shared", Subnet: "10.9.0.0/24", Gateway: "10.9.1.1", Labels: marker}, false},
		{"gateway is network", SwarmNetworkCreateReq{Name: "shared", Subnet: "10.9.0.0/24", Gateway: "10.9.0.0", Labels: marker}, false},
		{"gateway is broadcast", SwarmNetworkCreateReq{Name: "shared", Subnet: "10.9.0.0/24", Gateway: "10.9.0.255", Labels: marker}, false},
	} {
		err := tc.req.Validate()
		if tc.ok != (err == nil) {
			t.Errorf("%s: %v", tc.name, err)
		}
		if err != nil && !errors.Is(err, ErrSwarmWriteRefused) {
			t.Errorf("%s: not a refusal: %v", tc.name, err)
		}
	}
}

func TestEncryptionSafeEngine(t *testing.T) {
	for v, want := range map[string]bool{
		"29.1.3": true, "24.0.0": true, "23.0.3": true, "23.0.15": true, "23.1.0": true,
		"23.0.2": false, "22.0.9": false, "20.10.24": true, "20.10.23": false, "20.10.27": true,
		"19.03.15": false, "26.1.4-ce": true, "v25.0.1": true, "": false, "abc": false, "24": false, "24.x.1": false,
	} {
		if got := EncryptionSafeEngine(v); got != want {
			t.Errorf("%q: %v, want %v", v, got, want)
		}
	}
}

func TestSwarmNetworkRemoveValidate(t *testing.T) {
	for _, tc := range []struct {
		req SwarmNetworkRemoveReq
		ok  bool
	}{
		{SwarmNetworkRemoveReq{ID: strings.Repeat("a", 25), Name: "shared"}, true},
		{SwarmNetworkRemoveReq{ID: strings.Repeat("a", 64), Name: "shared"}, true},
		{SwarmNetworkRemoveReq{ID: strings.Repeat("a", 24), Name: "shared"}, false},
		{SwarmNetworkRemoveReq{ID: strings.Repeat("A", 25), Name: "shared"}, false},
		{SwarmNetworkRemoveReq{ID: strings.Repeat("a", 25), Name: ""}, false},
	} {
		if err := tc.req.Validate(); tc.ok != (err == nil) {
			t.Errorf("%+v: %v", tc.req, err)
		}
	}
}
