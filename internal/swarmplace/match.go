// Package swarmplace predicts where Swarm would place the tasks of a node
// that is drained, from one manager's view of nodes, services and tasks.
// It mirrors the filters of Swarm's scheduler that decide whether a node
// can take a task: availability, placement constraints, platforms,
// max_replicas_per_node, reserved CPU and memory, and host-mode ports.
package swarmplace

import (
	"net/netip"
	"strings"

	"github.com/dockmesh/dockmesh/internal/agents"
)

const (
	nodeLabelPrefix   = "node.labels."
	engineLabelPrefix = "engine.labels."
)

type constraint struct {
	key   string
	equal bool
	value string
}

// parseConstraint reads "key == value" or "key != value". The first
// operator found decides, as in Swarm; a constraint that doesn't parse
// matches no node.
func parseConstraint(s string) (constraint, bool) {
	for _, op := range []string{"==", "!="} {
		k, v, found := strings.Cut(s, op)
		if !found {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if k == "" || v == "" {
			return constraint{}, false
		}
		return constraint{key: k, equal: op == "==", value: v}, true
	}
	return constraint{}, false
}

// is applies the operator to whether the value equals one of what,
// compared without case as Swarm does.
func (c constraint) is(what string) bool {
	return strings.EqualFold(c.value, what) == c.equal
}

func (c constraint) matches(n agents.SwarmNode) bool {
	k := c.key
	switch {
	case strings.EqualFold(k, "node.id"):
		return c.is(n.ID)
	case strings.EqualFold(k, "node.hostname"):
		return c.is(n.Hostname)
	case strings.EqualFold(k, "node.role"):
		return c.is(n.Role)
	case strings.EqualFold(k, "node.platform.os"):
		return c.is(n.OS)
	case strings.EqualFold(k, "node.platform.arch"):
		return c.is(n.Arch)
	case strings.EqualFold(k, "node.ip"):
		return c.matchesIP(n.Addr)
	// Label keys are case-sensitive, the prefixes too.
	case strings.HasPrefix(k, nodeLabelPrefix):
		return c.is(n.Labels[k[len(nodeLabelPrefix):]])
	case strings.HasPrefix(k, engineLabelPrefix):
		return c.is(n.EngineLabels[k[len(engineLabelPrefix):]])
	}
	return false
}

// matchesIP compares the node's address with a single address or a
// subnet; a value that is neither matches no node.
func (c constraint) matchesIP(addr string) bool {
	ip, err := netip.ParseAddr(addr)
	if v, perr := netip.ParseAddr(c.value); perr == nil {
		return (err == nil && v == ip) == c.equal
	}
	if p, perr := netip.ParsePrefix(c.value); perr == nil {
		return (err == nil && p.Contains(ip)) == c.equal
	}
	return false
}

// firstUnmet returns the first constraint n does not meet, "" when it
// meets all of them.
func firstUnmet(constraints []string, n agents.SwarmNode) string {
	for _, s := range constraints {
		c, ok := parseConstraint(s)
		if !ok || !c.matches(n) {
			return s
		}
	}
	return ""
}

// normArch maps the architecture names daemons report to the ones images
// use.
func normArch(a string) string {
	switch strings.ToLower(a) {
	case "x86_64":
		return "amd64"
	case "aarch64":
		return "arm64"
	}
	return strings.ToLower(a)
}

// platformOK reports whether n runs one of platforms; no platforms means
// any node.
func platformOK(platforms []agents.SwarmPlatform, n agents.SwarmNode) bool {
	if len(platforms) == 0 {
		return true
	}
	for _, p := range platforms {
		if (p.Arch == "" || normArch(p.Arch) == normArch(n.Arch)) && (p.OS == "" || strings.EqualFold(p.OS, n.OS)) {
			return true
		}
	}
	return false
}
