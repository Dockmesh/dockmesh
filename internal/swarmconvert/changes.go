package swarmconvert

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/swarm"

	"github.com/dockmesh/dockmesh/internal/agents"
)

// Change is one way a running service differs from the spec it is compared
// with. From and To are set for settings that are never secret (image,
// replicas, ports, networks, mounts, placement); env variables and labels
// are named by key only, and every other field by its name only.
type Change struct {
	Field   string   `json:"field"`
	From    string   `json:"from,omitempty"`
	To      string   `json:"to,omitempty"`
	Added   []string `json:"added,omitempty"`
	Removed []string `json:"removed,omitempty"`
	Changed []string `json:"changed,omitempty"`
}

// Changes lists how running differs from want, by field, in the order of
// Diff's paths. Replica counts are left out: the spec hash doesn't cover
// them and the caller compares them with what Dockmesh last set.
func Changes(want, running swarm.ServiceSpec, netNames map[string]string) []Change {
	var out []Change
	seen := map[string]bool{}
	add := func(c Change) {
		if !seen[c.Field] {
			seen[c.Field] = true
			out = append(out, c)
		}
	}
	wc, rc := containerOf(want), containerOf(running)
	for _, p := range Diff(running, want, netNames) {
		switch {
		case p == "Mode.Replicated.Replicas":
		case p == "TaskTemplate.ContainerSpec.Image":
			add(Change{Field: "image", From: normalImage(wc.Image, pinnedImage(want)), To: normalImage(rc.Image, pinnedImage(running))})
		case p == "TaskTemplate.ContainerSpec.Env":
			add(keyChange("env", envMap(wc.Env), envMap(rc.Env)))
		case strings.HasPrefix(p, "Labels"):
			add(keyChange("labels", without(want.Labels, agents.LabelSpecHash), without(running.Labels, agents.LabelSpecHash)))
		case strings.HasPrefix(p, "TaskTemplate.ContainerSpec.Labels"):
			add(keyChange("container labels", wc.Labels, rc.Labels))
		case strings.HasPrefix(p, "EndpointSpec.Ports"):
			add(Change{Field: "ports", From: ports(want), To: ports(running)})
		case strings.HasPrefix(p, "TaskTemplate.Networks"):
			add(Change{Field: "networks", From: networks(want, netNames), To: networks(running, netNames)})
		case strings.HasPrefix(p, "TaskTemplate.ContainerSpec.Mounts"):
			add(Change{Field: "mounts", From: mounts(wc.Mounts), To: mounts(rc.Mounts)})
		case strings.HasPrefix(p, "TaskTemplate.Placement.Constraints"):
			add(Change{Field: "placement constraints", From: constraints(want), To: constraints(running)})
		case strings.HasPrefix(p, "Mode"):
			add(Change{Field: "mode", From: modeKind(want.Mode), To: modeKind(running.Mode)})
		case p == "TaskTemplate.ContainerSpec.Args":
			add(Change{Field: "command"})
		case p == "TaskTemplate.ContainerSpec.Command":
			add(Change{Field: "entrypoint"})
		default:
			add(Change{Field: p})
		}
	}
	return out
}

func containerOf(s swarm.ServiceSpec) swarm.ContainerSpec {
	if c := s.TaskTemplate.ContainerSpec; c != nil {
		return *c
	}
	return swarm.ContainerSpec{}
}

func pinnedImage(s swarm.ServiceSpec) bool { return strings.Contains(s.Labels[LabelImage], "@") }

func envMap(env []string) map[string]string {
	out := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		out[k] = v
	}
	return out
}

// keyChange names the keys added, removed and changed from want to running.
func keyChange(field string, want, running map[string]string) Change {
	c := Change{Field: field}
	for _, k := range slices.Sorted(maps.Keys(running)) {
		if v, ok := want[k]; !ok {
			c.Added = append(c.Added, k)
		} else if v != running[k] {
			c.Changed = append(c.Changed, k)
		}
	}
	for _, k := range slices.Sorted(maps.Keys(want)) {
		if _, ok := running[k]; !ok {
			c.Removed = append(c.Removed, k)
		}
	}
	return c
}

func ports(s swarm.ServiceSpec) string {
	if s.EndpointSpec == nil {
		return ""
	}
	var out []string
	for _, p := range s.EndpointSpec.Ports {
		proto := string(p.Protocol)
		if proto == "" {
			proto = "tcp"
		}
		pub := ""
		if p.PublishedPort != 0 {
			pub = strconv.FormatUint(uint64(p.PublishedPort), 10) + ":"
		}
		out = append(out, fmt.Sprintf("%s%d/%s", pub, p.TargetPort, proto))
	}
	slices.Sort(out)
	return strings.Join(out, ", ")
}

func networks(s swarm.ServiceSpec, netNames map[string]string) string {
	var out []string
	for _, n := range s.TaskTemplate.Networks {
		name := n.Target
		if v, ok := netNames[name]; ok {
			name = v
		}
		out = append(out, name)
	}
	slices.Sort(out)
	return strings.Join(out, ", ")
}

func mounts(ms []mount.Mount) string {
	var out []string
	for _, m := range ms {
		src := m.Source
		if src == "" {
			src = string(m.Type)
		}
		out = append(out, src+":"+m.Target)
	}
	slices.Sort(out)
	return strings.Join(out, ", ")
}

func constraints(s swarm.ServiceSpec) string {
	if s.TaskTemplate.Placement == nil {
		return ""
	}
	c := slices.Clone(s.TaskTemplate.Placement.Constraints)
	slices.Sort(c)
	return strings.Join(c, ", ")
}
