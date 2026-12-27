package handlers

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"path/filepath"
	"slices"
	"strings"

	composetypes "github.com/compose-spec/compose-go/v2/types"
	"github.com/moby/moby/api/types/swarm"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/settings"
	"github.com/dockmesh/dockmesh/internal/stacks"
	"github.com/dockmesh/dockmesh/internal/swarmconvert"
)

// stackConfigFile is the file: of a config the stack owns, relative to
// the stack folder with forward slashes, or as written when Outside.
type stackConfigFile struct {
	Path    string
	Outside bool
}

// stackConfigFiles lists the file: of every config of p the stack owns
// and a service uses, by compose key. p is loaded without resolving paths.
func stackConfigFiles(p *composetypes.Project) map[string]stackConfigFile {
	used := map[string]bool{}
	for _, svc := range p.Services {
		for _, r := range svc.Configs {
			used[r.Source] = true
		}
	}
	out := map[string]stackConfigFile{}
	for key, c := range p.Configs {
		if bool(c.External) || c.File == "" || c.Environment != "" || !used[key] {
			continue
		}
		if strings.HasPrefix(c.File, "~") || !filepath.IsLocal(c.File) {
			out[key] = stackConfigFile{Path: c.File, Outside: true}
			continue
		}
		out[key] = stackConfigFile{Path: filepath.ToSlash(filepath.Clean(c.File))}
	}
	return out
}

// stackObjectData reads the value of every secret and config the stack
// owns: secrets and environment: configs from the stack's environment,
// file: configs from the snapshot, content: from the file. What can't be
// read is refused; no value ever goes into a finding.
func stackObjectData(snap *stacks.Snapshot, project, unresolved *composetypes.Project, objs []swarmconvert.StackObject) (map[string][]byte, []swarmconvert.Finding) {
	files := stackConfigFiles(unresolved)
	data := map[string][]byte{}
	total := 0
	var refusals []swarmconvert.Finding
	refuse := func(k, code, msg string) {
		refusals = append(refusals, swarmconvert.Finding{Key: k, Code: code, Message: msg})
	}
	for _, o := range objs {
		key := o.Kind + "s." + o.Key
		var v []byte
		switch {
		case o.Env != "":
			val, ok := project.Environment[o.Env]
			if !ok || val == "" {
				refuse(key, "swarm_object_env_empty", fmt.Sprintf("%s %s takes its value from %s, which is empty or not set.", swarmconvert.Capitalize(o.Kind), o.Key, o.Env))
				continue
			}
			v = []byte(val)
		case o.Kind == agents.SwarmObjectConfig && o.File != "":
			f, inFile := files[o.Key]
			if f.Outside {
				refuse(key+".file", "swarm_config_file_outside", "The config file is outside the stack folder. Use a relative path inside it.")
				continue
			}
			read, ok := snap.EnvFiles[f.Path]
			switch {
			case !inFile || !ok || read.Missing:
				refuse(key+".file", "swarm_config_file_missing", "The config file doesn't exist in the stack folder.")
				continue
			case read.Err != nil:
				refuse(key+".file", "swarm_config_file_unreadable", "The config file can't be read: it is not a regular file, is too large or leaves the stack folder.")
				continue
			}
			v = read.Content
		case o.Content != "":
			v = []byte(o.Content)
		default:
			refuse(key, "swarm_config_no_source", "Config "+o.Key+" has no file:, content: or environment:.")
			continue
		}
		switch {
		case len(v) == 0:
			refuse(key, "swarm_object_empty", fmt.Sprintf("%s %s is empty; Docker needs at least one byte.", swarmconvert.Capitalize(o.Kind), o.Key))
			continue
		case len(v) > agents.MaxStackObjectBytes:
			refuse(key, "swarm_object_too_large", fmt.Sprintf("%s %s is larger than %d KB, the most Dockmesh puts into one Swarm secret or config.",
				swarmconvert.Capitalize(o.Kind), o.Key, agents.MaxStackObjectBytes/1024))
			continue
		}
		data[o.DataKey()] = v
		total += len(v)
	}
	if total > agents.MaxStackObjectsBytes {
		refuse("secrets and configs", "swarm_objects_too_large", fmt.Sprintf("The stack's secrets and configs are %d KB together, more than the %d MiB one deploy carries.",
			total/1024, agents.MaxStackObjectsBytes>>20))
	}
	return data, refusals
}

// stackObjectLabels refuses labels on the stack's secrets and configs that
// only Dockmesh and compose set.
func stackObjectLabels(p *composetypes.Project) []swarmconvert.Finding {
	var out []swarmconvert.Finding
	check := func(key string, labels composetypes.Labels) {
		for _, k := range slices.Sorted(maps.Keys(labels)) {
			if strings.HasPrefix(k, "dockmesh.") || strings.HasPrefix(k, "com.docker.compose.") {
				out = append(out, swarmconvert.Finding{Key: key + " labels " + k, Message: "This label is reserved for Dockmesh; remove it from the compose file."})
			}
		}
	}
	for key, s := range p.Secrets {
		if !bool(s.External) {
			check("secrets."+key, s.Labels)
		}
	}
	for key, c := range p.Configs {
		if !bool(c.External) {
			check("configs."+key, c.Labels)
		}
	}
	slices.SortFunc(out, func(a, b swarmconvert.Finding) int { return strings.Compare(a.Key, b.Key) })
	return out
}

// processNamingKey stands in for the stored key without a database.
var processNamingKey = func() []byte {
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		panic(err)
	}
	return k
}()

// swarmNamingKey is the per-install key the names of stack secrets and
// configs are hashed with, created on first use and stored sealed in the
// settings table. It is read from the table, not the settings cache, so a
// key rotation that seals it again is seen at once. A malformed key is
// replaced: every stack secret and config then gets a new name on its next
// deploy and rolls out once.
func (h *Handlers) swarmNamingKey(ctx context.Context) ([]byte, error) {
	if h.DB == nil {
		return processNamingKey, nil
	}
	h.namingKeyMu.Lock()
	defer h.namingKeyMu.Unlock()
	var stored string
	err := h.DB.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, settings.KeySwarmSecretNaming).Scan(&stored)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if stored != "" {
		// A key the secrets service can't open is an error, not a reason to
		// replace it: the service may only be missing its key for now.
		plain, err := h.Secrets.OpenString(stored)
		if err != nil {
			return nil, err
		}
		if k, err := hex.DecodeString(plain); err == nil && len(k) == 32 {
			return k, nil
		}
		slog.Warn("swarm naming key is malformed; making a new one, stack secrets and configs roll out once on their next deploy")
	}
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		return nil, err
	}
	sealed, err := h.Secrets.SealString(hex.EncodeToString(k))
	if err != nil {
		return nil, err
	}
	if _, err := h.DB.ExecContext(ctx, `INSERT INTO settings (key, value, updated_at) VALUES (?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = CURRENT_TIMESTAMP`, settings.KeySwarmSecretNaming, sealed); err != nil {
		return nil, err
	}
	return k, nil
}

// liveStackConfigs is the names of the configs Dockmesh created for stack
// on the cluster, or those its services use when the cluster's list is cut
// off. No manager with an agent new enough to create them means there are
// none.
func (h *Handlers) liveStackConfigs(ctx context.Context, clusterID, stack string) (map[string]bool, error) {
	if clusterID == "" || h.Clusters == nil {
		return nil, nil
	}
	managers, err := h.Clusters.WriteHosts(ctx, clusterID)
	if err != nil {
		return nil, err
	}
	return h.stackConfigsOn(ctx, managers, clusterID, stack)
}

func (h *Handlers) stackConfigsOn(ctx context.Context, managers []string, clusterID, stack string) (map[string]bool, error) {
	var lastErr error
	for _, m := range managers {
		if !h.swarm().SwarmTakesStackObjects(m) {
			continue
		}
		list, err := h.swarmObjectReads().SwarmObjects(ctx, m)
		if writeNotSent(err) {
			lastErr = err
			continue
		}
		if err != nil {
			return nil, err
		}
		if list.Truncated {
			return h.usedStackConfigs(ctx, clusterID, stack)
		}
		out := map[string]bool{}
		for _, o := range list.Configs {
			if agents.OwnedStackObject(o.Labels, stack) {
				out[o.Name] = true
			}
		}
		return out, nil
	}
	return nil, lastErr
}

// usedStackConfigs is the names of the configs the services of stack
// reference on the cluster.
func (h *Handlers) usedStackConfigs(ctx context.Context, clusterID, stack string) (map[string]bool, error) {
	exp, _, err := h.exportSwarmStack(ctx, clusterID, stack)
	if errors.Is(err, agents.ErrSwarmWriteRefused) {
		// The stack has no services there, or more than a deploy writes.
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, s := range exp.Services {
		if cs := s.Spec.TaskTemplate.ContainerSpec; cs != nil {
			for _, ref := range cs.Configs {
				out[ref.ConfigName] = true
			}
		}
	}
	return out, nil
}

// Status of a stack secret or config in a preview.
const (
	objectNew        = "new"
	objectUnchanged  = "unchanged"
	objectNewVersion = "new_version"
)

// swarmObjectPlan is one secret or config a deploy writes, as a preview
// shows it: never its value, and no size for a secret.
type swarmObjectPlan struct {
	Kind string `json:"kind"`
	Key  string `json:"key"`
	Name string `json:"name"`
	// Status is new, unchanged or new_version; empty when the cluster's
	// secrets and configs can't be read.
	Status   string   `json:"status,omitempty"`
	Size     int      `json:"size,omitempty"`
	Services []string `json:"services"`
}

// objectPlans lists what req writes of the stack's secrets and configs,
// compared with what the cluster has.
func (h *Handlers) objectPlans(ctx context.Context, clusterID string, req agents.SwarmDeployReq) []swarmObjectPlan {
	out := []swarmObjectPlan{}
	if len(req.Objects) == 0 {
		return out
	}
	var have *agents.SwarmObjectsResp
	if reader, err := h.Clusters.ReadHost(ctx, clusterID); err == nil {
		if list, err := h.swarmObjectReads().SwarmObjects(ctx, reader); err == nil && !list.Truncated {
			have = &list
		} else if err != nil {
			slog.Info("swarm preview: read secrets and configs", "cluster", clusterID, "err", err)
		}
	}
	for _, o := range req.Objects {
		p := swarmObjectPlan{Kind: o.Kind, Key: o.Labels[agents.LabelDockmeshKey], Name: o.Name, Services: []string{}}
		if o.Kind == agents.SwarmObjectConfig {
			p.Size = len(o.Data)
		}
		for _, s := range req.Services {
			if references(s.Spec.TaskTemplate.ContainerSpec, o) {
				p.Services = append(p.Services, s.Spec.Name)
			}
		}
		if have != nil {
			p.Status = objectStatus(*have, req.Stack, o)
		}
		out = append(out, p)
	}
	return out
}

// references reports whether cs mounts o.
func references(cs *swarm.ContainerSpec, o agents.SwarmObjectWrite) bool {
	if o.Kind == agents.SwarmObjectSecret {
		return slices.ContainsFunc(cs.Secrets, func(r *swarm.SecretReference) bool { return r.SecretName == o.Name })
	}
	return slices.ContainsFunc(cs.Configs, func(r *swarm.ConfigReference) bool { return r.ConfigName == o.Name })
}

func objectStatus(have agents.SwarmObjectsResp, stack string, o agents.SwarmObjectWrite) string {
	list := have.Secrets
	if o.Kind == agents.SwarmObjectConfig {
		list = have.Configs
	}
	status := objectNew
	for _, x := range list {
		if x.Name == o.Name {
			return objectUnchanged
		}
		if agents.OwnedStackObject(x.Labels, stack) && x.Labels[agents.LabelDockmeshKey] == o.Labels[agents.LabelDockmeshKey] {
			status = objectNewVersion
		}
	}
	return status
}

// stackObjectManager is the first of the cluster's managers whose agent
// handles the secrets and configs a stack owns.
func (h *Handlers) stackObjectManager(ctx context.Context, clusterID string) (string, bool) {
	managers, err := h.Clusters.WriteHosts(ctx, clusterID)
	if err != nil {
		return "", false
	}
	for _, m := range managers {
		if h.swarm().SwarmTakesStackObjects(m) {
			return m, true
		}
	}
	return "", false
}

// collectStackObjects removes the stack's secrets and configs no service
// uses any more, keeping the names in keep. The caller holds the stack's
// cluster lock, so no deploy creates one in between. A failure is logged
// and tried again next time; it never reaches the user.
func (h *Handlers) collectStackObjects(ctx context.Context, r *http.Request, clusterID, stack, manager, reason string, keep []string) {
	if manager == "" {
		var ok bool
		if manager, ok = h.stackObjectManager(ctx, clusterID); !ok {
			return
		}
	}
	res, err := h.swarm().SwarmCollectObjects(ctx, manager, agents.SwarmObjectsGCReq{Stack: stack, Keep: keep})
	if err != nil {
		slog.Info("swarm: collect unused stack secrets and configs", "stack", stack, "cluster", clusterID, "err", err)
		return
	}
	h.auditObjectRemoves(r, stack, clusterID, manager, reason, res.Secrets, res.Configs)
}

// auditObjectRemoves writes one entry per secret or config Dockmesh tried
// to remove; one already gone is left out.
func (h *Handlers) auditObjectRemoves(r *http.Request, stack, clusterID, manager, reason string, secrets, configs []agents.SwarmWriteResult) {
	details := func(x agents.SwarmWriteResult) map[string]any {
		return map[string]any{
			"stack": stack, "cluster": clusterID, "manager": manager, "id": x.ID, "result": x.Action, "error": x.Error, "reason": reason,
		}
	}
	for _, x := range secrets {
		if x.Action != agents.SwarmActionMissing {
			h.auditDetached(r, audit.ActionClusterSecretRemove, x.Name, details(x))
		}
	}
	for _, x := range configs {
		if x.Action != agents.SwarmActionMissing {
			h.auditDetached(r, audit.ActionClusterConfigRemove, x.Name, details(x))
		}
	}
}

// stackObjectNames is the names of the secrets and configs Dockmesh created
// for stack, read through manager, and those of them a service of another
// stack still uses, which a delete leaves in place. An agent too old for
// them has none to report: it can't have created any. A list cut short
// names what it has; the collect after the delete finds the rest by label.
func (h *Handlers) stackObjectNames(ctx context.Context, manager, stack string) (secrets, configs, used []string, err error) {
	secrets, configs, used = []string{}, []string{}, []string{}
	if !h.swarm().SwarmTakesStackObjects(manager) {
		return secrets, configs, used, nil
	}
	list, err := h.swarmObjectReads().SwarmObjects(ctx, manager)
	if err != nil {
		return secrets, configs, used, fmt.Errorf("%w: %w", errPruneUnknown, err)
	}
	pick := func(objs []agents.SwarmObject, out *[]string) {
		for _, o := range objs {
			if !agents.OwnedStackObject(o.Labels, stack) {
				continue
			}
			if slices.ContainsFunc(o.UsedBy, func(u agents.SwarmObjectUse) bool { return u.Stack != stack }) {
				used = append(used, o.Name)
				continue
			}
			*out = append(*out, o.Name)
		}
	}
	pick(list.Secrets, &secrets)
	pick(list.Configs, &configs)
	slices.Sort(secrets)
	slices.Sort(configs)
	slices.Sort(used)
	return secrets, configs, used, nil
}
