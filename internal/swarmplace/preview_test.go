package swarmplace

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"

	"github.com/dockmesh/dockmesh/internal/agents"
)

const gib = int64(1) << 30

func lab() []agents.SwarmNode {
	n := func(id, host, role string) agents.SwarmNode {
		return agents.SwarmNode{ID: id, Hostname: host, Role: role, State: "ready", Availability: "active",
			OS: "linux", Arch: "x86_64", NanoCPUs: 2e9, MemoryBytes: 4 * gib}
	}
	return []agents.SwarmNode{n("m1", "dm-swarm-m1", "manager"), n("m2", "dm-swarm-m2", "manager"), n("m3", "dm-swarm-m3", "manager"), n("w1", "dm-swarm-w1", "worker")}
}

func u64(v uint64) *uint64 { return &v }

func tasks(svc string, nodes ...string) []agents.SwarmPlacementTask {
	out := []agents.SwarmPlacementTask{}
	for i, n := range nodes {
		out = append(out, agents.SwarmPlacementTask{ID: svc + "-t" + string(rune('a'+i)), ServiceID: svc, NodeID: n, State: "running"})
	}
	return out
}

func impactOf(p Preview, name string) ServiceImpact {
	for _, s := range p.Services {
		if s.Name == name {
			return s
		}
	}
	return ServiceImpact{}
}

// A pinned service (constraint on w1, local volume), a spread one (3
// replicas, one per node) and a global one.
func TestDrainPreviewMixedStack(t *testing.T) {
	r := agents.SwarmPlacementResp{
		Nodes: lab(),
		Services: []agents.SwarmPlacementService{
			{ID: "p", Name: "s_pinned", Stack: "s", Mode: "replicated", Replicas: u64(1),
				Constraints: []string{"node.hostname == dm-swarm-w1"},
				LocalMounts: []agents.SwarmLocalMount{{Type: "volume", Source: "s_data", Target: "/data"}}},
			{ID: "sp", Name: "s_spread", Stack: "s", Mode: "replicated", Replicas: u64(3), MaxPerNode: 1},
			{ID: "g", Name: "s_glob", Stack: "s", Mode: "global"},
		},
	}
	r.Tasks = append(r.Tasks, tasks("p", "w1")...)
	r.Tasks = append(r.Tasks, tasks("sp", "m1", "m2", "w1")...)
	r.Tasks = append(r.Tasks, tasks("g", "m1", "m2", "m3", "w1")...)

	p, err := Compute(r, "w1", "drain")
	if err != nil {
		t.Fatal(err)
	}
	if p.Refused != "" {
		t.Fatalf("refused: %s", p.Refused)
	}
	pinned := impactOf(p, "s_pinned")
	if pinned.Outcome != OutcomeNoNode || pinned.Placeable != 0 || pinned.Tasks != 1 {
		t.Errorf("pinned: %+v", pinned)
	}
	want := []Reason{{Code: ReasonConstraint, Detail: "node.hostname == dm-swarm-w1", Nodes: []string{"dm-swarm-m1", "dm-swarm-m2", "dm-swarm-m3"}}}
	if !reflect.DeepEqual(pinned.Reasons, want) {
		t.Errorf("pinned reasons: %+v", pinned.Reasons)
	}
	if spread := impactOf(p, "s_spread"); spread.Outcome != OutcomeMoves || spread.Placeable != 1 {
		t.Errorf("spread: %+v", spread)
	}
	if glob := impactOf(p, "s_glob"); glob.Outcome != OutcomeGlobal || glob.Tasks != 1 {
		t.Errorf("glob: %+v", glob)
	}
	if !reflect.DeepEqual(p.Data, []DataWarning{{Service: "s_pinned", Type: "volume", Source: "s_data", Target: "/data"}}) {
		t.Errorf("data: %+v", p.Data)
	}
	if !slices.Contains(p.Info, InfoPendingStays) {
		t.Errorf("info: %v", p.Info)
	}
	if p.From != "active" || p.To != "drain" || p.Role != "worker" {
		t.Errorf("node fields: %+v", p)
	}
}

func TestDrainPreviewOutcomes(t *testing.T) {
	cases := []struct {
		name      string
		nodes     func([]agents.SwarmNode) []agents.SwarmNode
		svc       agents.SwarmPlacementService
		on        []string
		extra     []agents.SwarmPlacementTask
		extraSvc  []agents.SwarmPlacementService
		outcome   string
		placeable int
		reason    string
		detail    string
	}{
		{
			name: "max per node full everywhere else",
			svc:  agents.SwarmPlacementService{ID: "a", Name: "a", Mode: "replicated", Replicas: u64(4), MaxPerNode: 1},
			on:   []string{"w1", "m1", "m2", "m3"}, outcome: OutcomeNoNode, reason: ReasonMaxPerNode, detail: "1",
		},
		{
			name: "two tasks, one free slot",
			svc:  agents.SwarmPlacementService{ID: "a", Name: "a", Mode: "replicated", Replicas: u64(5), MaxPerNode: 2},
			on:   []string{"w1", "w1", "m1", "m1", "m2", "m2", "m3"}, outcome: OutcomePartial, placeable: 1, reason: ReasonMaxPerNode, detail: "2",
		},
		{
			name: "platform arm64 only",
			svc:  agents.SwarmPlacementService{ID: "a", Name: "a", Mode: "replicated", Replicas: u64(1), Platforms: []agents.SwarmPlatform{{OS: "linux", Arch: "arm64"}}},
			on:   []string{"w1"}, outcome: OutcomeNoNode, reason: ReasonPlatform, detail: "linux/arm64",
		},
		{
			name:     "memory reserved",
			svc:      agents.SwarmPlacementService{ID: "a", Name: "a", Mode: "replicated", Replicas: u64(1), ReserveMemory: 3 * gib},
			on:       []string{"w1"},
			extraSvc: []agents.SwarmPlacementService{{ID: "big", Name: "big", Mode: "global", ReserveMemory: 2 * gib}},
			extra:    tasks("big", "m1", "m2", "m3"),
			outcome:  OutcomeNoNode, reason: ReasonMemory,
		},
		{
			name: "cpu reserved",
			svc:  agents.SwarmPlacementService{ID: "a", Name: "a", Mode: "replicated", Replicas: u64(1), ReserveNanoCPUs: 3e9},
			on:   []string{"w1"}, outcome: OutcomeNoNode, reason: ReasonCPU,
		},
		{
			name: "host port taken",
			svc: agents.SwarmPlacementService{ID: "a", Name: "a", Mode: "replicated", Replicas: u64(1),
				HostPorts: []agents.SwarmPort{{Protocol: "tcp", TargetPort: 80, PublishedPort: 8080, PublishMode: "host"}}},
			on: []string{"w1"},
			extraSvc: []agents.SwarmPlacementService{{ID: "o", Name: "o", Mode: "global",
				HostPorts: []agents.SwarmPort{{Protocol: "tcp", TargetPort: 80, PublishedPort: 8080, PublishMode: "host"}}}},
			extra:   tasks("o", "m1", "m2", "m3"),
			outcome: OutcomeNoNode, reason: ReasonHostPort, detail: "8080/tcp",
		},
		{
			name: "the one node left that is active and ready",
			nodes: func(n []agents.SwarmNode) []agents.SwarmNode {
				n[0].Availability, n[1].Availability = "drain", "pause"
				return n
			},
			svc: agents.SwarmPlacementService{ID: "a", Name: "a", Mode: "replicated", Replicas: u64(1)},
			on:  []string{"w1"}, outcome: OutcomeMoves, placeable: 1,
		},
		{
			name: "spread placement counts what it placed",
			svc:  agents.SwarmPlacementService{ID: "a", Name: "a", Mode: "replicated", Replicas: u64(6), MaxPerNode: 2},
			on:   []string{"w1", "w1", "m1", "m2"}, outcome: OutcomeMoves, placeable: 2,
		},
		{
			name: "replicated job moves like a service",
			svc:  agents.SwarmPlacementService{ID: "a", Name: "a", Mode: "replicated-job", Constraints: []string{"node.role == worker"}},
			on:   []string{"w1"}, outcome: OutcomeNoNode, reason: ReasonConstraint, detail: "node.role == worker",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			nodes := lab()
			if tc.nodes != nil {
				nodes = tc.nodes(nodes)
			}
			r := agents.SwarmPlacementResp{Nodes: nodes, Services: append([]agents.SwarmPlacementService{tc.svc}, tc.extraSvc...)}
			r.Tasks = append(tasks(tc.svc.ID, tc.on...), tc.extra...)
			p, err := Compute(r, "w1", "drain")
			if err != nil {
				t.Fatal(err)
			}
			got := impactOf(p, tc.svc.Name)
			if got.Outcome != tc.outcome || got.Placeable != tc.placeable {
				t.Fatalf("got %s placeable %d, want %s placeable %d (%+v)", got.Outcome, got.Placeable, tc.outcome, tc.placeable, got)
			}
			if tc.reason == "" {
				if len(got.Reasons) != 0 {
					t.Errorf("unexpected reasons %+v", got.Reasons)
				}
				return
			}
			if !slices.ContainsFunc(got.Reasons, func(r Reason) bool { return r.Code == tc.reason && r.Detail == tc.detail }) {
				t.Errorf("reasons %+v miss %s %q", got.Reasons, tc.reason, tc.detail)
			}
		})
	}
}

func TestDrainPreviewDownAndInactiveReasons(t *testing.T) {
	nodes := lab()
	nodes[0].State = "down"
	nodes[1].Availability = "drain"
	r := agents.SwarmPlacementResp{
		Nodes:    nodes,
		Services: []agents.SwarmPlacementService{{ID: "a", Name: "a", Mode: "replicated", Replicas: u64(1), Constraints: []string{"node.role == worker"}}},
		Tasks:    tasks("a", "w1"),
	}
	p, err := Compute(r, "w1", "drain")
	if err != nil {
		t.Fatal(err)
	}
	want := []Reason{
		{Code: ReasonDown, Nodes: []string{"dm-swarm-m1"}},
		{Code: ReasonNotActive, Detail: "drain", Nodes: []string{"dm-swarm-m2"}},
		{Code: ReasonConstraint, Detail: "node.role == worker", Nodes: []string{"dm-swarm-m3"}},
	}
	if got := impactOf(p, "a").Reasons; !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
}

func TestPreviewRefusals(t *testing.T) {
	drainAll := func(n []agents.SwarmNode) []agents.SwarmNode {
		for i := range n {
			if n[i].ID != "m3" {
				n[i].Availability = "drain"
			}
		}
		return n
	}
	cases := []struct {
		name  string
		nodes func([]agents.SwarmNode) []agents.SwarmNode
		node  string
		to    string
		want  string
	}{
		{"drain with others active", nil, "w1", "drain", ""},
		{"same availability", nil, "w1", "active", RefuseUnchanged},
		{"drain the last active node", drainAll, "m3", "drain", RefuseLastActive},
		{"pause the last active node", drainAll, "m3", "pause", RefuseLastActive},
		{"activate a drained node", drainAll, "w1", "active", ""},
		{"drain a paused node with no active one", func(n []agents.SwarmNode) []agents.SwarmNode {
			n = drainAll(n)
			n[2].Availability = "pause"
			return n
		}, "m3", "drain", RefuseLastActive},
		{"drain a down node", func(n []agents.SwarmNode) []agents.SwarmNode {
			n = drainAll(n)
			n[2].State = "down"
			return n
		}, "m3", "drain", ""},
		{"others down", func(n []agents.SwarmNode) []agents.SwarmNode {
			n[0].State, n[1].State, n[2].State = "down", "down", "unknown"
			return n
		}, "w1", "pause", RefuseLastActive},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			nodes := lab()
			if tc.nodes != nil {
				nodes = tc.nodes(nodes)
			}
			p, err := Compute(agents.SwarmPlacementResp{Nodes: nodes}, tc.node, tc.to)
			if err != nil {
				t.Fatal(err)
			}
			if p.Refused != tc.want {
				t.Errorf("refused %q, want %q", p.Refused, tc.want)
			}
		})
	}
}

func TestPreviewInfo(t *testing.T) {
	nodes := lab()
	nodes[0].Availability, nodes[1].Availability = "drain", "drain"
	p, err := Compute(agents.SwarmPlacementResp{Nodes: nodes}, "m3", "drain")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(p.Info, InfoManagersNoTask) {
		t.Errorf("draining the last active manager: info %v", p.Info)
	}
	p, _ = Compute(agents.SwarmPlacementResp{Nodes: lab()}, "m3", "drain")
	if slices.Contains(p.Info, InfoManagersNoTask) {
		t.Errorf("other managers active: info %v", p.Info)
	}
	p, _ = Compute(agents.SwarmPlacementResp{Nodes: lab(), Tasks: tasks("x", "w1")}, "w1", "pause")
	if !reflect.DeepEqual(p.Info, []string{InfoPauseKeeps}) || len(p.Services) != 0 {
		t.Errorf("pause: %+v", p)
	}
}

func TestPreviewErrorsAndHash(t *testing.T) {
	if _, err := Compute(agents.SwarmPlacementResp{Nodes: lab()}, "nope", "drain"); !errors.Is(err, ErrNodeNotFound) {
		t.Errorf("unknown node: %v", err)
	}
	if _, err := Compute(agents.SwarmPlacementResp{Nodes: lab()}, "w1", "maintenance"); err == nil {
		t.Error("unknown availability accepted")
	}
	r := agents.SwarmPlacementResp{
		Nodes:    lab(),
		Services: []agents.SwarmPlacementService{{ID: "a", Name: "a", Mode: "replicated", Replicas: u64(1)}},
		Tasks:    tasks("a", "w1"),
	}
	a, _ := Compute(r, "w1", "drain")
	b, _ := Compute(r, "w1", "drain")
	if a.Hash() == "" || a.Hash() != b.Hash() {
		t.Fatalf("hash not stable: %s %s", a.Hash(), b.Hash())
	}
	r.Services[0].Constraints = []string{"node.role == worker"}
	c, _ := Compute(r, "w1", "drain")
	if c.Hash() == a.Hash() {
		t.Error("hash did not change with the outcome")
	}
	r.Services[0].Constraints = nil
	r.Nodes[3].Availability = "pause"
	d, _ := Compute(r, "w1", "drain")
	if d.Hash() == a.Hash() {
		t.Error("hash did not change with the node's availability")
	}
}

func TestReasonNodesAreCapped(t *testing.T) {
	nodes := []agents.SwarmNode{{ID: "t", Hostname: "target", Role: "worker", State: "ready", Availability: "active"}}
	for i := range 25 {
		nodes = append(nodes, agents.SwarmNode{ID: fmt.Sprintf("n%02d", i), Hostname: fmt.Sprintf("h%02d", i), Role: "worker", State: "ready", Availability: "active"})
	}
	r := agents.SwarmPlacementResp{
		Nodes:    nodes,
		Services: []agents.SwarmPlacementService{{ID: "a", Name: "a", Mode: "replicated", Replicas: u64(1), Constraints: []string{"node.hostname == target"}}},
		Tasks:    tasks("a", "t"),
	}
	p, err := Compute(r, "t", "drain")
	if err != nil {
		t.Fatal(err)
	}
	got := impactOf(p, "a").Reasons
	if len(got) != 1 || len(got[0].Nodes) != maxReasonNodes || got[0].More != 5 {
		t.Fatalf("reasons %+v", got)
	}
}
