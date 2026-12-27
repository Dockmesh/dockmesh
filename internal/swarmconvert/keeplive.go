package swarmconvert

import (
	"bytes"
	"fmt"

	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/api/types/swarm"
	"gopkg.in/yaml.v3"

	"github.com/dockmesh/dockmesh/internal/agents"
)

// Kept is a stack's compose file with the running specs of some of its
// services written in, and what its environment file gets for them.
type Kept struct {
	Compose string
	// Env are lines to append to the environment file; EnvKeys their
	// variable names.
	Env     string
	EnvKeys []string
	// Findings are the parts of the running services the file can't carry.
	Findings []Finding
}

// KeepLive writes the running specs of live into the stack's compose file
// current: each service's entry is replaced by what AdoptStack writes for
// it, and the networks, volumes, secrets and configs it uses that the file
// doesn't define are added. The rest of the file stays as it is. envTaken
// are the variables the environment file has already. A service keeps
// deploy.replicas only when keepReplicas names it, so a file that leaves
// the count to the running service still does. own maps the secrets and
// configs the file defines itself, as <kind>/<name in the Swarm>, to their
// compose keys; a service keeps using them by that key.
func KeepLive(stack, current string, live []swarm.Service, networks []network.Summary, envTaken, keepReplicas map[string]bool, own map[string]string) (*Kept, error) {
	a, err := adoptStack(stack, live, networks, envTaken, own)
	if err != nil {
		return nil, err
	}
	var doc, adopted yaml.Node
	if err := yaml.Unmarshal([]byte(current), &doc); err != nil {
		return nil, fmt.Errorf("read compose file: %w", err)
	}
	if err := yaml.Unmarshal([]byte(a.Compose), &adopted); err != nil {
		return nil, err
	}
	root, ok := docMapping(&doc)
	if !ok {
		return nil, fmt.Errorf("the compose file is not a mapping")
	}
	from, _ := docMapping(&adopted)
	services := childMapping(root, "services")
	if services == nil {
		return nil, fmt.Errorf("the compose file has no services")
	}
	if src := mapValue(from, "services"); src != nil {
		for i := 0; i+1 < len(src.Content); i += 2 {
			name, svc := src.Content[i].Value, src.Content[i+1]
			if !keepReplicas[name] {
				if deploy := mapValue(svc, "deploy"); deploy != nil {
					deleteKey(deploy, "replicas")
					if len(deploy.Content) == 0 {
						deleteKey(svc, "deploy")
					}
				}
			}
			setKey(services, name, svc)
		}
	}
	ownNets := map[string]bool{}
	for _, n := range networks {
		if n.Labels[agents.LabelDockmeshStack] == stack {
			ownNets[n.Name] = true
		}
	}
	for _, section := range []string{"networks", "volumes", "secrets", "configs"} {
		src := mapValue(from, section)
		if src == nil {
			continue
		}
		for i := 0; i+1 < len(src.Content); i += 2 {
			key, val := src.Content[i].Value, src.Content[i+1]
			dst := childMapping(root, section)
			if mapValue(dst, key) != nil {
				continue
			}
			if section == "networks" && ownNets[stack+"_"+key] {
				// A network Dockmesh created for the stack stays one the
				// file creates; default needs no definition.
				if key == "default" {
					continue
				}
				val = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			}
			setKey(dst, key, val)
		}
		if dst := mapValue(root, section); dst != nil && len(dst.Content) == 0 {
			deleteKey(root, section)
		}
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return &Kept{Compose: buf.String(), Env: a.Env, EnvKeys: a.EnvKeys, Findings: a.Findings}, nil
}

func docMapping(doc *yaml.Node) (*yaml.Node, bool) {
	if doc.Kind == yaml.DocumentNode && len(doc.Content) == 1 && doc.Content[0].Kind == yaml.MappingNode {
		return doc.Content[0], true
	}
	return nil, false
}

func mapValue(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

// childMapping returns the mapping under key, adding an empty one when
// the key is missing.
func childMapping(m *yaml.Node, key string) *yaml.Node {
	if v := mapValue(m, key); v != nil {
		if v.Kind != yaml.MappingNode {
			*v = yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		}
		return v
	}
	v := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	setKey(m, key, v)
	return v
}

func setKey(m *yaml.Node, key string, val *yaml.Node) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			m.Content[i+1] = val
			return
		}
	}
	m.Content = append(m.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, val)
}

func deleteKey(m *yaml.Node, key string) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			m.Content = append(m.Content[:i], m.Content[i+2:]...)
			return
		}
	}
}
