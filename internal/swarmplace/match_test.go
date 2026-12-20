package swarmplace

import (
	"testing"

	"github.com/dockmesh/dockmesh/internal/agents"
)

// The cases follow the node filter of Swarm's scheduler: equality without
// case on values, case-sensitive label keys, the first operator decides,
// unknown keys and unparsable constraints match no node.
func TestConstraintMatches(t *testing.T) {
	n := agents.SwarmNode{
		ID: "abc123", Hostname: "dm-swarm-w1", Role: "worker", OS: "linux", Arch: "x86_64", Addr: "192.168.10.244",
		Labels:       map[string]string{"zone": "a", "Disk": "ssd"},
		EngineLabels: map[string]string{"tier": "edge"},
	}
	cases := []struct {
		c    string
		want bool
	}{
		{"node.hostname == dm-swarm-w1", true},
		{"node.hostname==DM-SWARM-W1", true},
		{"node.hostname != dm-swarm-w1", false},
		{"node.hostname == dm-swarm-m1", false},
		{"node.hostname != dm-swarm-m1", true},
		{"NODE.HOSTNAME == dm-swarm-w1", true},
		{"node.id == abc123", true},
		{"node.id == abc", false},
		{"node.role == worker", true},
		{"node.role == WORKER", true},
		{"node.role == manager", false},
		{"node.role != manager", true},
		{"node.platform.os == linux", true},
		{"node.platform.os == windows", false},
		{"node.platform.arch == x86_64", true},
		{"node.platform.arch == amd64", false},
		{"node.labels.zone == a", true},
		{"node.labels.zone == A", true},
		{"node.labels.zone != a", false},
		{"node.labels.Zone == a", false},
		{"node.labels.Disk == ssd", true},
		{"node.labels.missing == x", false},
		{"node.labels.missing != x", true},
		{"engine.labels.tier == edge", true},
		{"engine.labels.tier != edge", false},
		{"Node.Labels.zone == a", false},
		{"node.ip == 192.168.10.244", true},
		{"node.ip != 192.168.10.244", false},
		{"node.ip == 192.168.10.0/24", true},
		{"node.ip != 192.168.10.0/24", false},
		{"node.ip == 10.0.0.0/8", false},
		{"node.ip == not-an-ip", false},
		{"node.ip != not-an-ip", false},
		{"node.unknown == x", false},
		{"node.hostname", false},
		{"node.hostname ==", false},
		{"== x", false},
	}
	for _, tc := range cases {
		t.Run(tc.c, func(t *testing.T) {
			got := firstUnmet([]string{tc.c}, n) == ""
			if got != tc.want {
				t.Errorf("%q on %s: got %v, want %v", tc.c, n.Hostname, got, tc.want)
			}
		})
	}
}

func TestFirstUnmetReturnsTheFailingConstraint(t *testing.T) {
	n := agents.SwarmNode{ID: "x", Hostname: "m1", Role: "manager"}
	if got := firstUnmet([]string{"node.role == manager", "node.hostname == m2"}, n); got != "node.hostname == m2" {
		t.Errorf("got %q", got)
	}
	if got := firstUnmet(nil, n); got != "" {
		t.Errorf("no constraints: got %q", got)
	}
}

func TestPlatformOK(t *testing.T) {
	amd := agents.SwarmNode{OS: "linux", Arch: "x86_64"}
	arm := agents.SwarmNode{OS: "linux", Arch: "aarch64"}
	cases := []struct {
		name      string
		platforms []agents.SwarmPlatform
		node      agents.SwarmNode
		want      bool
	}{
		{"none means any", nil, arm, true},
		{"amd64 image on x86_64", []agents.SwarmPlatform{{OS: "linux", Arch: "amd64"}}, amd, true},
		{"arm64 image on aarch64", []agents.SwarmPlatform{{OS: "linux", Arch: "arm64"}}, arm, true},
		{"arm64 image on x86_64", []agents.SwarmPlatform{{OS: "linux", Arch: "arm64"}}, amd, false},
		{"multi-arch", []agents.SwarmPlatform{{OS: "linux", Arch: "arm64"}, {OS: "linux", Arch: "amd64"}}, amd, true},
		{"os only", []agents.SwarmPlatform{{OS: "linux"}}, arm, true},
		{"other os", []agents.SwarmPlatform{{OS: "windows", Arch: "amd64"}}, amd, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := platformOK(tc.platforms, tc.node); got != tc.want {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}
