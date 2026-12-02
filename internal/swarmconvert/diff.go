package swarmconvert

import (
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/distribution/reference"
	"github.com/moby/moby/api/types/swarm"

	"github.com/dockmesh/dockmesh/internal/agents"
)

// Diff names the fields in which the spec a deploy writes differs from
// the spec a service runs with, as dotted paths ("TaskTemplate.ContainerSpec.User").
// netNames maps network ids to names, as the converter names networks.
// What every deploy sets anew (the image digest, the platforms, the spec
// hash, the force-update counter, the ids of secrets and configs) and
// what the daemon fills in with its defaults don't count.
func Diff(running, deploy swarm.ServiceSpec, netNames map[string]string) []string {
	var out []string
	walkDiff("", canonical(running, netNames), canonical(deploy, netNames), &out)
	slices.Sort(out)
	return out
}

// canonical is spec in a form that is the same before a deploy writes it
// and after the daemon stored it: what the manager sets anew is left out,
// the defaults the daemon fills in are filled in, network ids are named
// and zero values are dropped. The kind of service mode stays even when it
// has no settings.
func canonical(spec swarm.ServiceSpec, netNames map[string]string) map[string]any {
	spec.Labels = maps.Clone(spec.Labels)
	delete(spec.Labels, agents.LabelSpecHash)
	t := spec.TaskTemplate
	if c := t.ContainerSpec; c != nil {
		cc := *c
		cc.Image = normalImage(cc.Image, strings.Contains(spec.Labels[LabelImage], "@"))
		if cc.Isolation == "default" {
			cc.Isolation = ""
		}
		cc.Env = effectiveEnv(cc.Env)
		if cc.StopGracePeriod == nil {
			d := 10 * time.Second
			cc.StopGracePeriod = &d
		}
		cc.Secrets = slices.Clone(cc.Secrets)
		for i, r := range cc.Secrets {
			if r != nil {
				x := *r
				x.SecretID = ""
				cc.Secrets[i] = &x
			}
		}
		cc.Configs = slices.Clone(cc.Configs)
		for i, r := range cc.Configs {
			if r != nil {
				x := *r
				x.ConfigID = ""
				cc.Configs[i] = &x
			}
		}
		t.ContainerSpec = &cc
	}
	if t.Runtime == swarm.RuntimeContainer {
		t.Runtime = ""
	}
	if p := t.Placement; p != nil {
		pp := *p
		pp.Platforms = nil
		t.Placement = &pp
	}
	rp := swarm.RestartPolicy{}
	if t.RestartPolicy != nil {
		rp = *t.RestartPolicy
	}
	if rp.Condition == "" {
		rp.Condition = swarm.RestartPolicyConditionAny
	}
	if rp.Delay == nil {
		d := 5 * time.Second
		rp.Delay = &d
	}
	t.RestartPolicy = &rp
	t.ForceUpdate = 0
	t.Networks = slices.Clone(t.Networks)
	for i, n := range t.Networks {
		if name, ok := netNames[n.Target]; ok {
			t.Networks[i].Target = name
		}
	}
	slices.SortFunc(t.Networks, func(x, y swarm.NetworkAttachmentConfig) int { return strings.Compare(x.Target, y.Target) })
	spec.TaskTemplate = t
	spec.UpdateConfig = updateDefaults(spec.UpdateConfig)
	spec.RollbackConfig = updateDefaults(spec.RollbackConfig)
	if r := spec.Mode.Replicated; r != nil && r.Replicas == nil {
		one := uint64(1)
		spec.Mode.Replicated = &swarm.ReplicatedService{Replicas: &one}
	}
	if e := spec.EndpointSpec; e != nil {
		ee := *e
		if ee.Mode == swarm.ResolutionModeVIP {
			ee.Mode = ""
		}
		ee.Ports = slices.Clone(ee.Ports)
		for i := range ee.Ports {
			if ee.Ports[i].Protocol == "" {
				ee.Ports[i].Protocol = "tcp"
			}
		}
		spec.EndpointSpec = &ee
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		panic("swarmconvert: marshal service spec: " + err.Error())
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		panic("swarmconvert: unmarshal service spec: " + err.Error())
	}
	out, _ := pruneZero(v).(map[string]any)
	if out == nil {
		out = map[string]any{}
	}
	if kind := modeKind(spec.Mode); kind != "" {
		mode, _ := out["Mode"].(map[string]any)
		if mode == nil {
			mode = map[string]any{}
			out["Mode"] = mode
		}
		if mode[kind] == nil {
			mode[kind] = map[string]any{}
		}
	}
	return out
}

// effectiveEnv is env as a container gets it: for a variable listed twice
// the last entry wins, and the order doesn't matter.
func effectiveEnv(env []string) []string {
	if len(env) == 0 {
		return env
	}
	last := map[string]string{}
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		last[k] = kv
	}
	return slices.Sorted(maps.Values(last))
}

// updateDefaults fills in what the daemon sets in an update or rollback
// config it gets without them.
func updateDefaults(u *swarm.UpdateConfig) *swarm.UpdateConfig {
	c := swarm.UpdateConfig{Parallelism: 1}
	if u != nil {
		c = *u
	}
	if c.FailureAction == "" {
		c.FailureAction = swarm.UpdateFailureActionPause
	}
	if c.Monitor == 0 {
		c.Monitor = 5 * time.Second
	}
	if c.Order == "" {
		c.Order = swarm.UpdateOrderStopFirst
	}
	return &c
}

// modeKind is the JSON name of the mode spec runs in.
func modeKind(m swarm.ServiceMode) string {
	switch {
	case m.Replicated != nil:
		return "Replicated"
	case m.Global != nil:
		return "Global"
	case m.ReplicatedJob != nil:
		return "ReplicatedJob"
	case m.GlobalJob != nil:
		return "GlobalJob"
	}
	return ""
}

// normalImage writes image the way the manager names it after pinning:
// with the default tag and without the digest it adds to a tag. pinned
// says the file named a digest itself (the stack image label carries it);
// that digest stays, so an outside switch to another one shows. An image
// given by digest only keeps it too.
func normalImage(image string, pinned bool) string {
	ref, err := reference.ParseNormalizedNamed(image)
	if err != nil {
		return stripDigest(image)
	}
	if _, ok := ref.(reference.Digested); ok && pinned {
		return reference.FamiliarString(ref)
	}
	if t, ok := ref.(reference.Tagged); ok {
		if tagged, err := reference.WithTag(reference.TrimNamed(ref), t.Tag()); err == nil {
			return reference.FamiliarString(tagged)
		}
	}
	if _, ok := ref.(reference.Digested); ok {
		return reference.FamiliarString(ref)
	}
	return reference.FamiliarString(reference.TagNameOnly(ref))
}

// pruneZero drops null, zero and empty values, so a field the daemon
// fills with its default and one left unset compare equal.
func pruneZero(v any) any {
	switch x := v.(type) {
	case map[string]any:
		for k, val := range x {
			if p := pruneZero(val); p == nil {
				delete(x, k)
			} else {
				x[k] = p
			}
		}
		if len(x) == 0 {
			return nil
		}
		return x
	case []any:
		out := make([]any, 0, len(x))
		for _, val := range x {
			p := pruneZero(val)
			if p == nil {
				p = map[string]any{}
			}
			out = append(out, p)
		}
		if len(out) == 0 {
			return nil
		}
		return out
	case string:
		if x == "" {
			return nil
		}
	case bool:
		if !x {
			return nil
		}
	case float64:
		if x == 0 {
			return nil
		}
	}
	return v
}

func walkDiff(path string, a, b any, out *[]string) {
	am, aok := a.(map[string]any)
	bm, bok := b.(map[string]any)
	if aok && bok {
		keys := map[string]bool{}
		for k := range am {
			keys[k] = true
		}
		for k := range bm {
			keys[k] = true
		}
		for k := range keys {
			p := k
			if path != "" {
				p = path + "." + k
			}
			walkDiff(p, am[k], bm[k], out)
		}
		return
	}
	if !reflect.DeepEqual(a, b) {
		*out = append(*out, path)
	}
}
