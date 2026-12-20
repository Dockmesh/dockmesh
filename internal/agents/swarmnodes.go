package agents

import (
	"net/netip"
	"strings"

	"github.com/moby/moby/api/types/swarm"
)

// SwarmNode is one entry of a Swarm manager's node list. Only a manager
// can list nodes; the list is what links hosts to a cluster.
type SwarmNode struct {
	ID           string `json:"id"`
	Hostname     string `json:"hostname,omitempty"`
	Role         string `json:"role"` // "manager" | "worker"
	State        string `json:"state,omitempty"`
	Availability string `json:"availability,omitempty"`
	Leader       bool   `json:"leader,omitempty"`
	Reachability string `json:"reachability,omitempty"`
	Addr         string `json:"addr,omitempty"`
	// ManagerAddr is the address:port a manager listens on for joins and
	// Raft (2377 unless changed with --listen-addr).
	ManagerAddr   string `json:"manager_addr,omitempty"`
	EngineVersion string `json:"engine_version,omitempty"`
	NanoCPUs      int64  `json:"nano_cpus,omitempty"`
	MemoryBytes   int64  `json:"memory_bytes,omitempty"`
	// TLSIssuer is IssuerKeyID of the issuer of the node's certificate;
	// it changes when the Swarm's CA is rotated.
	TLSIssuer string `json:"tls_issuer,omitempty"`
	// Labels are the node labels an admin set (node.labels.* in
	// constraints), EngineLabels those of the daemon (engine.labels.*).
	Labels       map[string]string `json:"labels,omitempty"`
	EngineLabels map[string]string `json:"engine_labels,omitempty"`
	OS           string            `json:"os,omitempty"`
	Arch         string            `json:"arch,omitempty"`
}

// SwarmNodesResp is the agent's answer to FrameReqSwarmNodes.
type SwarmNodesResp struct {
	Nodes []SwarmNode `json:"nodes"`
	// TrustRoot is the Swarm's root CA (PEM) as the manager reports it.
	TrustRoot string `json:"trust_root,omitempty"`
	// DataPathPort is the UDP port of the overlay data path (VXLAN), 0
	// from agents that predate it.
	DataPathPort uint32 `json:"data_path_port,omitempty"`
}

// maxSwarmNodes bounds what the server accepts from one manager.
const maxSwarmNodes = 2000

// SwarmNodesFrom converts a daemon's node list.
func SwarmNodesFrom(nodes []swarm.Node) []SwarmNode {
	out := make([]SwarmNode, 0, len(nodes))
	for _, n := range nodes {
		sn := SwarmNode{
			ID:            n.ID,
			Hostname:      n.Description.Hostname,
			Role:          string(n.Spec.Role),
			State:         string(n.Status.State),
			Availability:  string(n.Spec.Availability),
			Addr:          n.Status.Addr,
			EngineVersion: n.Description.Engine.EngineVersion,
			NanoCPUs:      n.Description.Resources.NanoCPUs,
			MemoryBytes:   n.Description.Resources.MemoryBytes,
			TLSIssuer:     IssuerKeyID(n.Description.TLSInfo.CertIssuerPublicKey),
			Labels:        n.Spec.Labels,
			EngineLabels:  n.Description.Engine.Labels,
			OS:            n.Description.Platform.OS,
			Arch:          n.Description.Platform.Architecture,
		}
		if n.ManagerStatus != nil {
			sn.Leader = n.ManagerStatus.Leader
			sn.Reachability = string(n.ManagerStatus.Reachability)
			sn.ManagerAddr = n.ManagerStatus.Addr
		}
		out = append(out, sn)
	}
	return SanitizeSwarmNodes(out)
}

// SanitizeSwarmNodes drops entries whose id or role don't look like what
// dockerd reports and blanks fields that don't fit their format. The list
// comes from the agent host and is not trusted beyond that.
func SanitizeSwarmNodes(nodes []SwarmNode) []SwarmNode {
	out := make([]SwarmNode, 0, min(len(nodes), maxSwarmNodes))
	seen := map[string]bool{}
	for _, n := range nodes {
		if len(out) == maxSwarmNodes {
			break
		}
		id := token(n.ID, 64, "")
		if id == "" || seen[id] || (n.Role != "manager" && n.Role != "worker") {
			continue
		}
		seen[id] = true
		out = append(out, SwarmNode{
			ID:            id,
			Hostname:      hostname(n.Hostname),
			Role:          n.Role,
			State:         token(n.State, 16, ""),
			Availability:  token(n.Availability, 16, ""),
			Leader:        n.Leader && n.Role == "manager",
			Reachability:  token(n.Reachability, 16, ""),
			Addr:          addr(n.Addr),
			ManagerAddr:   managerAddr(n.ManagerAddr, n.Role),
			EngineVersion: token(strings.ToLower(n.EngineVersion), 64, ".-+~"),
			NanoCPUs:      max(n.NanoCPUs, 0),
			MemoryBytes:   max(n.MemoryBytes, 0),
			TLSIssuer:     token(n.TLSIssuer, 64, ""),
			Labels:        labels(n.Labels),
			EngineLabels:  labels(n.EngineLabels),
			OS:            token(strings.ToLower(n.OS), 32, ""),
			Arch:          token(strings.ToLower(n.Arch), 32, "_-"),
		})
	}
	return out
}

// addr returns s when it is an IP address, else "".
func addr(s string) string {
	a, err := netip.ParseAddr(s)
	if err != nil {
		return ""
	}
	return a.String()
}

// managerAddr returns s when it is an IP address with a port and role is
// manager, else "".
func managerAddr(s, role string) string {
	if role != "manager" {
		return ""
	}
	ap, err := netip.ParseAddrPort(s)
	if err != nil || ap.Port() == 0 {
		return ""
	}
	return ap.String()
}

// hostname returns s when it is a plausible host name (letters, digits,
// '.', '-', '_', at most 253 characters), else "".
func hostname(s string) string {
	if token(strings.ToLower(s), 253, ".-_") == "" {
		return ""
	}
	return s
}
