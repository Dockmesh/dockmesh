package compose

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	swarmLabelPrefix = "com.docker.stack."
	// maxSwarmNameWarnings bounds the work on a file whose YAML aliases
	// repeat the same labels many times.
	maxSwarmNameWarnings = 20
)

// SwarmNameWarnings names what the compose files of a host stack would
// put in the way of a Swarm stack: labels that make its containers,
// networks and volumes show as part of one, and overlay networks, which
// exist in the whole Swarm under the name a Swarm stack may need. Labels
// and names with variables are taken as written. At most
// maxSwarmNameWarnings are returned, one per object for its labels.
func SwarmNameWarnings(stack string, composeFiles []string) []string {
	var out []string
	add := func(w string) {
		if len(out) < maxSwarmNameWarnings && !slices.Contains(out, w) {
			out = append(out, w)
		}
	}
	labels := func(kind, name string, raw any) {
		if len(out) == maxSwarmNameWarnings {
			return
		}
		if k := swarmLabel(raw); k != "" {
			add(fmt.Sprintf("%s %q: label %q makes it show as part of a Swarm stack", kind, name, k))
		}
	}
	for _, file := range composeFiles {
		var doc any
		if yaml.Unmarshal([]byte(file), &doc) != nil {
			continue
		}
		top := asMap(doc)
		services := asMap(top["services"])
		for _, name := range slices.Sorted(maps.Keys(services)) {
			labels("service", name, asMap(services[name])["labels"])
		}
		for _, kind := range []string{"network", "volume"} {
			set := asMap(top[kind+"s"])
			for _, key := range slices.Sorted(maps.Keys(set)) {
				r := asMap(set[key])
				if isExternal(r["external"]) {
					continue
				}
				labels(kind, key, r["labels"])
				if kind != "network" || r["driver"] != "overlay" {
					continue
				}
				name, ok := r["name"].(string)
				if !ok || name == "" {
					name = stack + "_" + key
				}
				add(fmt.Sprintf("network %q: the overlay network %q exists in the whole Swarm; a Swarm stack that needs this name can't deploy", key, name))
			}
		}
	}
	return out
}

// swarmLabel returns the first label of a decoded labels map or list that
// belongs to Swarm stacks, or "".
func swarmLabel(raw any) string {
	first := ""
	check := func(k string) {
		if strings.HasPrefix(k, swarmLabelPrefix) && (first == "" || k < first) {
			first = k
		}
	}
	if list, ok := raw.([]any); ok {
		for _, e := range list {
			if s, ok := e.(string); ok {
				k, _, _ := strings.Cut(s, "=")
				check(k)
			}
		}
		return first
	}
	for k := range asMap(raw) {
		check(k)
	}
	return first
}
