package swarmconvert

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"

	"github.com/moby/moby/api/types/swarm"

	"github.com/dockmesh/dockmesh/internal/agents"
)

// SpecHash is the dockmesh.spec-hash of spec: the SHA-256 of its
// canonical form without the replica count and without the label itself,
// so scaling a service is not a change to what Dockmesh deployed. The
// spec a deploy writes and the one the daemon keeps afterwards hash the
// same; netNames maps the network ids the daemon stores to their names.
func SpecHash(spec swarm.ServiceSpec, netNames map[string]string) string {
	if spec.Mode.Replicated != nil {
		spec.Mode.Replicated = &swarm.ReplicatedService{}
	}
	b, err := json.Marshal(canonical(spec, netNames))
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// WithSpecHash returns spec labelled with its SpecHash.
func WithSpecHash(spec swarm.ServiceSpec) swarm.ServiceSpec {
	h := SpecHash(spec, nil)
	spec.Labels = maps.Clone(spec.Labels)
	if spec.Labels == nil {
		spec.Labels = map[string]string{}
	}
	spec.Labels[agents.LabelSpecHash] = h
	return spec
}
