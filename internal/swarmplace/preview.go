package swarmplace

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/dockmesh/dockmesh/internal/agents"
)

// ErrNodeNotFound: the node is not in the manager's node list.
var ErrNodeNotFound = errors.New("node not found in the Swarm")

// Why a change is refused.
const (
	RefuseUnchanged  = "unchanged"
	RefuseLastActive = "last_active"
)

// What happens to a service's tasks on the node.
const (
	OutcomeMoves   = "moves"
	OutcomePartial = "partial"
	OutcomeNoNode  = "no_node"
	OutcomeGlobal  = "global"
)

// Why a node can't take a task.
const (
	ReasonDown       = "down"
	ReasonNotActive  = "not_active"
	ReasonConstraint = "constraint"
	ReasonPlatform   = "platform"
	ReasonMaxPerNode = "max_per_node"
	ReasonCPU        = "cpu"
	ReasonMemory     = "memory"
	ReasonHostPort   = "host_port"
)

// Notes that go with a preview.
const (
	InfoPendingStays   = "pending_stays"
	InfoManagersNoTask = "managers_no_tasks"
	InfoPauseKeeps     = "pause_keeps_tasks"
)

// Reason is one cause that keeps a task off Nodes (hostnames, or ids for
// nodes without one). Nodes names at most maxReasonNodes; More counts the
// rest.
type Reason struct {
	Code   string   `json:"code"`
	Detail string   `json:"detail,omitempty"`
	Nodes  []string `json:"nodes"`
	More   int      `json:"more,omitempty"`
}

// maxReasonNodes bounds the answer for large clusters: every blocked
// service lists its reasons.
const maxReasonNodes = 20

// ServiceImpact is what a drain does to one service with tasks on the
// node. Tasks counts those tasks; Placeable how many of them find another
// node.
type ServiceImpact struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	Stack     string   `json:"stack,omitempty"`
	Mode      string   `json:"mode"`
	Replicas  *uint64  `json:"replicas,omitempty"`
	Tasks     int      `json:"tasks"`
	Placeable int      `json:"placeable"`
	Outcome   string   `json:"outcome"`
	Reasons   []Reason `json:"reasons,omitempty"`
}

// DataWarning names data a moving task leaves behind on the node.
type DataWarning struct {
	Service string `json:"service"`
	Type    string `json:"type"`
	Source  string `json:"source,omitempty"`
	Target  string `json:"target"`
}

// Preview is the predicted effect of setting a node's availability.
type Preview struct {
	NodeID   string          `json:"node_id"`
	Hostname string          `json:"hostname,omitempty"`
	Role     string          `json:"role"`
	State    string          `json:"state,omitempty"`
	From     string          `json:"from"`
	To       string          `json:"to"`
	Refused  string          `json:"refused,omitempty"`
	Services []ServiceImpact `json:"services"`
	Data     []DataWarning   `json:"data"`
	Info     []string        `json:"info"`
	// Truncated is set when the manager had more services or tasks than
	// one answer carries; the prediction may then miss some.
	Truncated bool `json:"truncated,omitempty"`
}

// Hash binds a confirmation to this exact prediction: a change of the
// node or of any service's outcome makes a new one.
func (p Preview) Hash() string {
	b, err := json.Marshal(p)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func usable(n agents.SwarmNode) bool {
	return n.State == "ready" && n.Availability == agents.NodeActive
}

// node is a candidate's free capacity while tasks are placed on it.
type node struct {
	agents.SwarmNode
	freeCPU, freeMem int64
	tasks            int
	perService       map[string]int
	ports            map[string]bool
}

func portKey(p agents.SwarmPort) string {
	proto := p.Protocol
	if proto == "" {
		proto = "tcp"
	}
	return fmt.Sprintf("%d/%s", p.PublishedPort, proto)
}

// Compute predicts what setting node nodeID to availability to does.
func Compute(r agents.SwarmPlacementResp, nodeID, to string) (Preview, error) {
	if !agents.ValidAvailability(to) {
		return Preview{}, fmt.Errorf("unknown availability %q", to)
	}
	i := slices.IndexFunc(r.Nodes, func(n agents.SwarmNode) bool { return n.ID == nodeID })
	if i < 0 {
		return Preview{}, ErrNodeNotFound
	}
	target := r.Nodes[i]
	p := Preview{
		NodeID: target.ID, Hostname: target.Hostname, Role: target.Role, State: target.State,
		From: target.Availability, To: to, Services: []ServiceImpact{}, Data: []DataWarning{}, Info: []string{},
		Truncated: r.Truncated,
	}
	others := 0
	for _, n := range r.Nodes {
		if n.ID != nodeID && usable(n) {
			others++
		}
	}
	switch {
	case p.From == to:
		p.Refused = RefuseUnchanged
		return p, nil
	case to != agents.NodeActive && others == 0 && target.State == "ready":
		p.Refused = RefuseLastActive
	}
	switch to {
	case agents.NodeActive:
		return p, nil
	case agents.NodePause:
		p.Info = append(p.Info, InfoPauseKeeps)
		return p, nil
	}

	svcByID := map[string]agents.SwarmPlacementService{}
	for _, s := range r.Services {
		svcByID[s.ID] = s
	}
	cands := map[string]*node{}
	for _, n := range r.Nodes {
		if n.ID != nodeID {
			cands[n.ID] = &node{SwarmNode: n, freeCPU: n.NanoCPUs, freeMem: n.MemoryBytes, perService: map[string]int{}, ports: map[string]bool{}}
		}
	}
	onTarget := map[string]int{}
	for _, t := range r.Tasks {
		if t.NodeID == nodeID {
			onTarget[t.ServiceID]++
			continue
		}
		c := cands[t.NodeID]
		if c == nil {
			continue
		}
		c.tasks++
		c.perService[t.ServiceID]++
		if s, ok := svcByID[t.ServiceID]; ok {
			c.freeCPU -= s.ReserveNanoCPUs
			c.freeMem -= s.ReserveMemory
			for _, port := range s.HostPorts {
				c.ports[portKey(port)] = true
			}
		}
	}

	order := make([]agents.SwarmPlacementService, 0, len(onTarget))
	for id := range onTarget {
		if s, ok := svcByID[id]; ok {
			order = append(order, s)
		}
	}
	sort.Slice(order, func(i, j int) bool { return order[i].Name < order[j].Name })
	nodes := sortedNodes(cands)
	blocked := false
	for _, s := range order {
		imp := ServiceImpact{ID: s.ID, Name: s.Name, Stack: s.Stack, Mode: s.Mode, Replicas: s.Replicas, Tasks: onTarget[s.ID]}
		if s.Mode == "global" || s.Mode == "global-job" {
			imp.Outcome = OutcomeGlobal
			p.Services = append(p.Services, imp)
			continue
		}
		for range imp.Tasks {
			c := pick(s, nodes)
			if c == nil {
				break
			}
			place(s, c)
			imp.Placeable++
		}
		switch imp.Placeable {
		case imp.Tasks:
			imp.Outcome = OutcomeMoves
		case 0:
			imp.Outcome = OutcomeNoNode
		default:
			imp.Outcome = OutcomePartial
		}
		if imp.Outcome != OutcomeMoves {
			blocked = true
			imp.Reasons = reasons(s, nodes)
		}
		for _, m := range s.LocalMounts {
			p.Data = append(p.Data, DataWarning{Service: s.Name, Type: m.Type, Source: m.Source, Target: m.Target})
		}
		p.Services = append(p.Services, imp)
	}
	if blocked {
		p.Info = append(p.Info, InfoPendingStays)
	}
	if target.Role == "manager" && !slices.ContainsFunc(r.Nodes, func(n agents.SwarmNode) bool {
		return n.ID != nodeID && n.Role == "manager" && n.Availability == agents.NodeActive
	}) {
		p.Info = append(p.Info, InfoManagersNoTask)
	}
	return p, nil
}

func sortedNodes(m map[string]*node) []*node {
	out := make([]*node, 0, len(m))
	for _, n := range m {
		out = append(out, n)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// why returns the first reason c can't take a task of s, "" when it can.
func why(s agents.SwarmPlacementService, c *node) (code, detail string) {
	switch {
	case c.State != "ready":
		return ReasonDown, ""
	case c.Availability != agents.NodeActive:
		return ReasonNotActive, c.Availability
	}
	if u := firstUnmet(s.Constraints, c.SwarmNode); u != "" {
		return ReasonConstraint, u
	}
	if !platformOK(s.Platforms, c.SwarmNode) {
		list := make([]string, 0, len(s.Platforms))
		for _, p := range s.Platforms {
			list = append(list, strings.Trim(p.OS+"/"+p.Arch, "/"))
		}
		return ReasonPlatform, strings.Join(list, ", ")
	}
	if n := c.perService[s.ID]; s.MaxPerNode > 0 && n >= 0 && uint64(n) >= s.MaxPerNode {
		return ReasonMaxPerNode, fmt.Sprint(s.MaxPerNode)
	}
	if s.ReserveNanoCPUs > 0 && c.freeCPU < s.ReserveNanoCPUs {
		return ReasonCPU, ""
	}
	if s.ReserveMemory > 0 && c.freeMem < s.ReserveMemory {
		return ReasonMemory, ""
	}
	for _, port := range s.HostPorts {
		if c.ports[portKey(port)] {
			return ReasonHostPort, portKey(port)
		}
	}
	return "", ""
}

// pick chooses the node Swarm's spread would favour: fewest tasks of the
// service, then fewest tasks overall.
func pick(s agents.SwarmPlacementService, nodes []*node) *node {
	var best *node
	for _, c := range nodes {
		if code, _ := why(s, c); code != "" {
			continue
		}
		if best == nil || c.perService[s.ID] < best.perService[s.ID] ||
			c.perService[s.ID] == best.perService[s.ID] && c.tasks < best.tasks {
			best = c
		}
	}
	return best
}

func place(s agents.SwarmPlacementService, c *node) {
	c.tasks++
	c.perService[s.ID]++
	c.freeCPU -= s.ReserveNanoCPUs
	c.freeMem -= s.ReserveMemory
	for _, port := range s.HostPorts {
		c.ports[portKey(port)] = true
	}
}

// reasons groups the nodes by why each can't take another task of s.
func reasons(s agents.SwarmPlacementService, nodes []*node) []Reason {
	out := []Reason{}
	for _, c := range nodes {
		code, detail := why(s, c)
		if code == "" {
			continue
		}
		name := c.Hostname
		if name == "" {
			name = c.ID
		}
		i := slices.IndexFunc(out, func(r Reason) bool { return r.Code == code && r.Detail == detail })
		if i < 0 {
			out = append(out, Reason{Code: code, Detail: detail})
			i = len(out) - 1
		}
		if len(out[i].Nodes) == maxReasonNodes {
			out[i].More++
			continue
		}
		out[i].Nodes = append(out[i].Nodes, name)
	}
	return out
}
