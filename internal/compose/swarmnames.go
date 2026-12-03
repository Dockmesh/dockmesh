package compose

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	swarmLabelPrefix = "com.docker.stack."
	// maxSwarmNameWarnings and the precision of %.100q bound the work and
	// the answer for a file whose YAML aliases repeat the same content.
	maxSwarmNameWarnings = 20
)

// swarmNamesDoc keeps labels as nodes: decoding them would copy an aliased
// map for every service that uses it.
type swarmNamesDoc struct {
	Services map[string]struct {
		Labels yaml.Node `yaml:"labels"`
	} `yaml:"services"`
	Networks map[string]swarmNamesResource `yaml:"networks"`
	Volumes  map[string]swarmNamesResource `yaml:"volumes"`
}

type swarmNamesResource struct {
	External yaml.Node `yaml:"external"`
	Driver   string    `yaml:"driver"`
	Name     string    `yaml:"name"`
	Labels   yaml.Node `yaml:"labels"`
}

// SwarmNameWarnings names what the compose files of a host stack would
// put in the way of a Swarm stack: labels that make its containers,
// networks and volumes show as part of one, and overlay networks, which
// exist in the whole Swarm under the name a Swarm stack may need. Labels
// and names with variables are taken as written. At most
// maxSwarmNameWarnings are returned, one per object for its labels.
func SwarmNameWarnings(stack string, composeFiles []string) []string {
	var out []string
	// add reports whether there is room for more.
	add := func(format string, args ...any) bool {
		if w := fmt.Sprintf(format, args...); !slices.Contains(out, w) {
			out = append(out, w)
		}
		return len(out) < maxSwarmNameWarnings
	}
	// Aliased labels are searched once, however many objects use them.
	aliased := map[*yaml.Node]string{}
	swarmLabel := func(n yaml.Node) string {
		if n.Kind != yaml.AliasNode {
			return firstSwarmLabel(&n)
		}
		k, seen := aliased[n.Alias]
		if !seen {
			k = firstSwarmLabel(n.Alias)
			aliased[n.Alias] = k
		}
		return k
	}
	const labelText = "%s %.100q: label %.100q makes it show as part of a Swarm stack"
	for _, file := range composeFiles {
		var doc swarmNamesDoc
		var typeErr *yaml.TypeError
		// A type error leaves out only the parts it names.
		if err := yaml.Unmarshal([]byte(file), &doc); err != nil && !errors.As(err, &typeErr) {
			continue
		}
		for _, name := range slices.Sorted(maps.Keys(doc.Services)) {
			if k := swarmLabel(doc.Services[name].Labels); k != "" && !add(labelText, "service", name, k) {
				return out
			}
		}
		for _, key := range slices.Sorted(maps.Keys(doc.Networks)) {
			n := doc.Networks[key]
			if externalNode(n.External) {
				continue
			}
			if k := swarmLabel(n.Labels); k != "" && !add(labelText, "network", key, k) {
				return out
			}
			if n.Driver != "overlay" {
				continue
			}
			name := n.Name
			if name == "" {
				name = stack + "_" + key
			}
			if !add("network %.100q: the overlay network %.100q exists in the whole Swarm; a Swarm stack that needs this name can't deploy", key, name) {
				return out
			}
		}
		for _, key := range slices.Sorted(maps.Keys(doc.Volumes)) {
			v := doc.Volumes[key]
			if externalNode(v.External) {
				continue
			}
			if k := swarmLabel(v.Labels); k != "" && !add(labelText, "volume", key, k) {
				return out
			}
		}
	}
	return out
}

func externalNode(n yaml.Node) bool {
	return n.Kind == yaml.MappingNode || n.Kind == yaml.ScalarNode && n.Value == "true"
}

// firstSwarmLabel returns the first key of a labels map or list that belongs to
// Swarm stacks, or "".
func firstSwarmLabel(n *yaml.Node) string {
	step := 1
	switch n.Kind {
	case yaml.MappingNode:
		step = 2
	case yaml.SequenceNode:
	default:
		return ""
	}
	for i := 0; i < len(n.Content); i += step {
		if k := n.Content[i].Value; strings.HasPrefix(k, swarmLabelPrefix) {
			if step == 1 {
				k, _, _ = strings.Cut(k, "=")
			}
			return k
		}
	}
	return ""
}
