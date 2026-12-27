package swarmconvert

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"os"
	"strings"

	"github.com/compose-spec/compose-go/v2/types"
	"github.com/moby/moby/api/types/swarm"

	"github.com/dockmesh/dockmesh/internal/agents"
)

// fileRef is the name, uid, gid and mode a secret or config reference
// mounts its file with, with the CLI's defaults.
func fileRef(ref types.FileReferenceConfig) (name, uid, gid string, mode os.FileMode, err error) {
	name, uid, gid, mode = ref.Target, ref.UID, ref.GID, 0o444
	if name == "" {
		name = ref.Source
	}
	if uid == "" {
		uid = "0"
	}
	if gid == "" {
		gid = "0"
	}
	if ref.Mode != nil {
		if *ref.Mode < 0 || *ref.Mode > 0o7777 {
			return "", "", "", 0, fmt.Errorf("%s: mode %o is not a file mode", ref.Source, *ref.Mode)
		}
		mode = os.FileMode(*ref.Mode)
	}
	return name, uid, gid, mode, nil
}

// StackObject is a secret or config the stack owns that a service uses.
// The deploy reads its value from Env, File or Content and names it after
// a hash of the value (BindObjects).
type StackObject struct {
	Kind string // agents.SwarmObjectSecret or agents.SwarmObjectConfig
	Key  string // the compose key
	// Name is the name before the hash: name: from the file, or
	// <stack>_<key>.
	Name   string
	Labels map[string]string
	// Env is the variable that holds the value (environment:), File the
	// path the loader resolved (file:), Content the inline value
	// (content:). Exactly one is set.
	Env     string
	File    string
	Content string
}

// convertSecrets references the secrets svc uses by name: external ones by
// the name the Swarm knows, the stack's own by their name before the hash,
// which BindObjects replaces.
func convertSecrets(svc types.ServiceConfig, secrets types.Secrets) ([]*swarm.SecretReference, error) {
	var out []*swarm.SecretReference
	for _, ref := range svc.Secrets {
		s, ok := secrets[ref.Source]
		if !ok {
			continue
		}
		name, uid, gid, mode, err := fileRef(types.FileReferenceConfig(ref))
		if err != nil {
			return nil, fmt.Errorf("secrets %w", err)
		}
		// compose-go turns the default target into /run/secrets/<name>; the
		// CLI sends the bare name, which Swarm mounts at the same place.
		if rest, ok := strings.CutPrefix(name, "/run/secrets/"); ok && rest != "" && !strings.Contains(rest, "/") {
			name = rest
		}
		out = append(out, &swarm.SecretReference{
			SecretName: s.Name,
			File:       &swarm.SecretReferenceFileTarget{Name: name, UID: uid, GID: gid, Mode: mode},
		})
	}
	return out, nil
}

// convertConfigs is convertSecrets for configs.
func convertConfigs(svc types.ServiceConfig, configs types.Configs) ([]*swarm.ConfigReference, error) {
	var out []*swarm.ConfigReference
	for _, ref := range svc.Configs {
		c, ok := configs[ref.Source]
		if !ok {
			continue
		}
		name, uid, gid, mode, err := fileRef(types.FileReferenceConfig(ref))
		if err != nil {
			return nil, fmt.Errorf("configs %w", err)
		}
		out = append(out, &swarm.ConfigReference{
			ConfigName: c.Name,
			File:       &swarm.ConfigReferenceFileTarget{Name: name, UID: uid, GID: gid, Mode: mode},
		})
	}
	return out, nil
}

// stackObjects lists the secrets and configs of project that the stack
// owns and a service uses, sorted by kind and key. A name shared by two of
// them, or by one of them and an external one, is an error: the service
// references could not be told apart.
func stackObjects(project *types.Project) ([]StackObject, error) {
	usedS, usedC := usedObjects(project)
	var out []StackObject
	names := map[string]string{}
	claim := func(kind, key, name string) error {
		if other, ok := names[kind+"/"+name]; ok {
			return fmt.Errorf("%ss.%s and %s share the name %s", kind, key, other, name)
		}
		names[kind+"/"+name] = kind + "s." + key
		return nil
	}
	for _, key := range sortedKeys(project.Secrets) {
		s := project.Secrets[key]
		if bool(s.External) {
			if err := claim("secret", key, s.Name); err != nil {
				return nil, err
			}
			continue
		}
		if !usedS[key] {
			continue
		}
		if err := claim("secret", key, s.Name); err != nil {
			return nil, err
		}
		out = append(out, StackObject{Kind: agents.SwarmObjectSecret, Key: key, Name: s.Name, Labels: s.Labels, Env: s.Environment})
	}
	for _, key := range sortedKeys(project.Configs) {
		c := project.Configs[key]
		if bool(c.External) {
			if err := claim("config", key, c.Name); err != nil {
				return nil, err
			}
			continue
		}
		if !usedC[key] {
			continue
		}
		if err := claim("config", key, c.Name); err != nil {
			return nil, err
		}
		out = append(out, StackObject{
			Kind: agents.SwarmObjectConfig, Key: key, Name: c.Name, Labels: c.Labels,
			Env: c.Environment, File: c.File, Content: c.Content,
		})
	}
	return out, nil
}

// usedObjects is the keys of the secrets and configs a service references.
func usedObjects(project *types.Project) (secrets, configs map[string]bool) {
	secrets, configs = map[string]bool{}, map[string]bool{}
	for _, svc := range project.Services {
		for _, r := range svc.Secrets {
			secrets[r.Source] = true
		}
		for _, r := range svc.Configs {
			configs[r.Source] = true
		}
	}
	return secrets, configs
}

// DataKey is the key of an object's value in the map BindObjects takes.
func (o StackObject) DataKey() string { return o.Kind + "/" + o.Key }

// ObjectName is the Swarm name of o with value data: the name before the
// hash, then the first 8 hex digits of an HMAC with namingKey over stack,
// key and value. A plain hash would let anyone who sees the name guess a
// short password offline, and configs carry those too.
func ObjectName(o StackObject, stack string, data, namingKey []byte) string {
	m := hmac.New(sha256.New, namingKey)
	parts := []string{stack, o.Key}
	if o.Kind == agents.SwarmObjectConfig {
		// Keeps a config and a secret of the same key and value from showing
		// they are equal. Secrets go without, so deployed names stay the same.
		parts = append([]string{o.Kind}, parts...)
	}
	for _, p := range parts {
		m.Write([]byte(p))
		m.Write([]byte{0})
	}
	m.Write(data)
	return o.Name + "_" + hex.EncodeToString(m.Sum(nil)[:4])
}

// plainConfigName is the name v0.7.0-rc.1 gave a config, after a hash
// without a key.
func plainConfigName(o StackObject, data []byte) string {
	h := sha256.Sum256(data)
	return o.Name + "_" + hex.EncodeToString(h[:4])
}

// BindObjects names every stack object after its value, points the
// service references at those names and returns what the deploy writes.
// data holds each value by DataKey; a missing value refuses the object.
// live holds the names of the configs the cluster has of the stack: one
// named by v0.7.0-rc.1 keeps its name while its value stays, so the
// services that use it are not redeployed.
func (r *Result) BindObjects(stack string, data map[string][]byte, namingKey []byte, live map[string]bool) ([]agents.SwarmObjectWrite, []Finding) {
	var (
		out      []agents.SwarmObjectWrite
		refusals []Finding
	)
	final := map[string]string{}
	for _, o := range r.Objects {
		v, ok := data[o.DataKey()]
		if !ok {
			continue
		}
		name := ObjectName(o, stack, v, namingKey)
		if o.Kind == agents.SwarmObjectConfig {
			if old := plainConfigName(o, v); live[old] {
				name = old
			}
		}
		if !agents.ValidStackObjectName(name) {
			refusals = append(refusals, Finding{Key: o.Kind + "s." + o.Key, Code: "swarm_object_name",
				Message: fmt.Sprintf("%s name %s would be longer than Docker allows (%d) or has characters Docker refuses. Shorten the stack or %s name, or set name:.",
					Capitalize(o.Kind), name, agents.MaxSwarmObjectName, o.Kind)})
			continue
		}
		labels := maps.Clone(o.Labels)
		if labels == nil {
			labels = map[string]string{}
		}
		labels[LabelNamespace] = stack
		labels[agents.LabelDockmeshObject] = agents.ObjectKindStack
		labels[agents.LabelDockmeshKey] = o.Key
		out = append(out, agents.SwarmObjectWrite{Kind: o.Kind, Name: name, Labels: labels, Data: v})
		final[o.Kind+"/"+o.Name] = name
	}
	for i := range r.Services {
		cs := r.Services[i].TaskTemplate.ContainerSpec
		if cs == nil {
			continue
		}
		for _, ref := range cs.Secrets {
			if n, ok := final[agents.SwarmObjectSecret+"/"+ref.SecretName]; ok {
				ref.SecretName = n
			}
		}
		for _, ref := range cs.Configs {
			if n, ok := final[agents.SwarmObjectConfig+"/"+ref.ConfigName]; ok {
				ref.ConfigName = n
			}
		}
	}
	return out, refusals
}

// Capitalize upper-cases the first letter of an ASCII word.
func Capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
