package agents

import (
	"strings"
	"testing"

	"github.com/moby/moby/api/types/swarm"
)

func TestValidJoinAddr(t *testing.T) {
	cases := []struct {
		in       string
		withPort bool
		want     bool
	}{
		{"", false, true},
		{"10.0.0.5", false, true},
		{"fd00::5", false, true},
		{"10.0.0.5:2377", true, true},
		{"10.0.0.5:2377", false, false},
		{"[fd00::5]:2377", true, true},
		{"10.0.0.5:0", true, false},
		{"eth0", false, true},
		{"enp0s31f6", true, true},
		{"fe80::1%eth0", false, false},
		{"a-very-long-interface-name", false, false},
		{"eth0; rm -rf /", false, false},
		{"-eth0", false, false},
	}
	for _, c := range cases {
		if got := ValidJoinAddr(c.in, c.withPort); got != c.want {
			t.Errorf("ValidJoinAddr(%q, %v) = %v, want %v", c.in, c.withPort, got, c.want)
		}
	}
}

func TestScrubJoinToken(t *testing.T) {
	in := "join failed: token SWMTKN-1-abc123-def456 rejected by 10.0.0.1"
	got := ScrubJoinToken(in)
	if strings.Contains(got, "SWMTKN") || !strings.Contains(got, "10.0.0.1") {
		t.Fatalf("%q", got)
	}
	for _, tok := range []string{"SWMTKN-1-abc-def", "SWMTKN-1-" + strings.Repeat("a", 50) + "-" + strings.Repeat("b", 25)} {
		if !ValidJoinToken(tok) {
			t.Fatalf("%s refused", tok)
		}
	}
	for _, tok := range []string{"", "SWMTKN-1-ABC-def", "SWMTKN-2-abc-def", "SWMTKN-1-abc-def\n", "x SWMTKN-1-abc-def"} {
		if ValidJoinToken(tok) {
			t.Fatalf("%q accepted", tok)
		}
	}
}

func TestSanitizeProbe(t *testing.T) {
	req := NetProbeReq{Targets: []NetProbeTarget{{Addr: "10.0.0.1", Port: 2377}, {Addr: "10.0.0.1", Port: 7946}, {Addr: "10.0.0.2", Port: 2377}}}
	resp := NetProbeResp{Results: []NetProbeResult{
		{Addr: "10.0.0.1", Port: 7946, Error: "dial tcp: some long text"},
		{Addr: "10.0.0.1", Port: 2377, OK: true},
		{Addr: "10.9.9.9", Port: 2377, OK: true},
	}}
	got := SanitizeProbe(req, resp)
	want := []NetProbeResult{
		{Addr: "10.0.0.1", Port: 2377, OK: true},
		{Addr: "10.0.0.1", Port: 7946, Error: ProbeErrFailed},
		{Addr: "10.0.0.2", Port: 2377, Error: ProbeErrFailed},
	}
	if len(got.Results) != len(want) {
		t.Fatalf("%+v", got)
	}
	for i := range want {
		if got.Results[i] != want[i] {
			t.Fatalf("%d: %+v, want %+v", i, got.Results[i], want[i])
		}
	}
}

func TestSwarmNodesManagerAddr(t *testing.T) {
	nodes := SwarmNodesFrom([]swarm.Node{
		{ID: "m1", Spec: swarm.NodeSpec{Role: swarm.NodeRoleManager}, ManagerStatus: &swarm.ManagerStatus{Addr: "10.0.0.1:2377", Reachability: "reachable"}},
		{ID: "m2", Spec: swarm.NodeSpec{Role: swarm.NodeRoleManager}, ManagerStatus: &swarm.ManagerStatus{Addr: "m2.example:2377"}},
		{ID: "w1", Spec: swarm.NodeSpec{Role: swarm.NodeRoleWorker}, ManagerStatus: &swarm.ManagerStatus{Addr: "10.0.0.3:2377"}},
	})
	got := map[string]string{}
	for _, n := range nodes {
		got[n.ID] = n.ManagerAddr
	}
	if got["m1"] != "10.0.0.1:2377" || got["m2"] != "" || got["w1"] != "" {
		t.Fatalf("%v", got)
	}
}
