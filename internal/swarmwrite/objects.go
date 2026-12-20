package swarmwrite

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"

	"github.com/dockmesh/dockmesh/internal/agents"
)

// swarmObject is a secret or config as the write frames see it.
type swarmObject struct {
	id     string
	name   string
	labels map[string]string
}

// objectRemoveTries covers tasks that still hold a secret or config for a
// few seconds after their service is removed.
var (
	objectRemoveTries = 5
	objectRemoveWait  = 2 * time.Second
)

// objectsNamed returns the secrets or configs whose name is exactly one of
// names. The name filter matches prefixes, hence the check.
func objectsNamed(ctx context.Context, cli API, kind string, names []string) (map[string]swarmObject, error) {
	out := map[string]swarmObject{}
	if len(names) == 0 {
		return out, nil
	}
	f := client.Filters{}
	want := map[string]bool{}
	for _, n := range names {
		f = f.Add("name", n)
		want[n] = true
	}
	all, err := listObjects(ctx, cli, kind, f)
	if err != nil {
		return nil, err
	}
	for _, o := range all {
		if want[o.name] {
			out[o.name] = o
		}
	}
	return out, nil
}

func listObjects(ctx context.Context, cli API, kind string, f client.Filters) ([]swarmObject, error) {
	var out []swarmObject
	if kind == agents.SwarmObjectSecret {
		res, err := cli.SecretList(ctx, client.SecretListOptions{Filters: f})
		if err != nil {
			return nil, fmt.Errorf("list secrets: %w", err)
		}
		for _, s := range res.Items {
			out = append(out, swarmObject{id: s.ID, name: s.Spec.Name, labels: s.Spec.Labels})
		}
		return out, nil
	}
	res, err := cli.ConfigList(ctx, client.ConfigListOptions{Filters: f})
	if err != nil {
		return nil, fmt.Errorf("list configs: %w", err)
	}
	for _, c := range res.Items {
		out = append(out, swarmObject{id: c.ID, name: c.Spec.Name, labels: c.Spec.Labels})
	}
	return out, nil
}

// existingObjects reads which of objs exist, by kind and name, and refuses
// when a name belongs to something that is not stack's.
func existingObjects(ctx context.Context, cli API, stack string, objs []agents.SwarmObjectWrite) (map[string]map[string]swarmObject, error) {
	out := map[string]map[string]swarmObject{}
	for _, kind := range []string{agents.SwarmObjectSecret, agents.SwarmObjectConfig} {
		have, err := objectsNamed(ctx, cli, kind, slices.Sorted(maps.Keys(agents.StackObjectNames(objs, kind))))
		if err != nil {
			return nil, err
		}
		for _, name := range slices.Sorted(maps.Keys(have)) {
			if !agents.OwnedStackObject(have[name].labels, stack) {
				return nil, fmt.Errorf("%w: %s %s exists and was not created by Dockmesh for stack %s", agents.ErrSwarmWriteRefused, kind, name, stack)
			}
		}
		out[kind] = have
	}
	return out, nil
}

// writeObjects creates the objects that don't exist yet and reports every
// one, in the order of objs. The ids of all of them end up in ids.
func writeObjects(ctx context.Context, cli API, objs []agents.SwarmObjectWrite, have map[string]map[string]swarmObject, out *agents.SwarmDeployResp) (ids map[string]map[string]string, failedName string) {
	ids = map[string]map[string]string{agents.SwarmObjectSecret: {}, agents.SwarmObjectConfig: {}}
	for _, o := range objs {
		var r agents.SwarmWriteResult
		if cur, ok := have[o.Kind][o.Name]; ok {
			r = agents.SwarmWriteResult{Name: o.Name, ID: cur.id, Action: agents.SwarmActionExists}
		} else {
			r = createObject(ctx, cli, o)
		}
		if o.Kind == agents.SwarmObjectSecret {
			out.Secrets = append(out.Secrets, r)
		} else {
			out.Configs = append(out.Configs, r)
		}
		if r.Action == agents.SwarmActionFailed || r.Action == agents.SwarmActionUnknown {
			return ids, o.Kind + " " + o.Name + ": " + r.Error
		}
		ids[o.Kind][o.Name] = r.ID
	}
	return ids, ""
}

func createObject(ctx context.Context, cli API, o agents.SwarmObjectWrite) agents.SwarmWriteResult {
	ann := swarm.Annotations{Name: o.Name, Labels: maps.Clone(o.Labels)}
	var (
		id  string
		err error
	)
	if o.Kind == agents.SwarmObjectSecret {
		var res client.SecretCreateResult
		res, err = cli.SecretCreate(ctx, client.SecretCreateOptions{Spec: swarm.SecretSpec{Annotations: ann, Data: o.Data}})
		id = res.ID
	} else {
		var res client.ConfigCreateResult
		res, err = cli.ConfigCreate(ctx, client.ConfigCreateOptions{Spec: swarm.ConfigSpec{Annotations: ann, Data: o.Data}})
		id = res.ID
	}
	if err != nil {
		return failed(ctx, o.Name, "", err)
	}
	return agents.SwarmWriteResult{Name: o.Name, ID: id, Action: agents.SwarmActionCreated}
}

// fillObjectRefs sets the ids of the references to the stack's own
// objects; resolveRefs has done the external ones.
func fillObjectRefs(svcs []agents.SwarmServiceWrite, ids map[string]map[string]string) {
	for _, w := range svcs {
		for _, r := range w.Spec.TaskTemplate.ContainerSpec.Secrets {
			if id := ids[agents.SwarmObjectSecret][r.SecretName]; id != "" {
				r.SecretID = id
			}
		}
		for _, r := range w.Spec.TaskTemplate.ContainerSpec.Configs {
			if id := ids[agents.SwarmObjectConfig][r.ConfigName]; id != "" {
				r.ConfigID = id
			}
		}
	}
}

func removeObject(ctx context.Context, cli API, kind, id string) error {
	var err error
	for i := 0; i < objectRemoveTries; i++ {
		if kind == agents.SwarmObjectSecret {
			_, err = cli.SecretRemove(ctx, id, client.SecretRemoveOptions{})
		} else {
			_, err = cli.ConfigRemove(ctx, id, client.ConfigRemoveOptions{})
		}
		if err == nil || cerrdefs.IsNotFound(err) {
			return nil
		}
		if i+1 < objectRemoveTries {
			select {
			case <-ctx.Done():
				return errors.Join(err, ctx.Err())
			case <-time.After(objectRemoveWait):
			}
		}
	}
	return err
}

// ownedObjects checks the named objects of a remove; one that exists and
// is not the stack's refuses the request.
func ownedObjects(ctx context.Context, cli API, stack, kind string, names []string) (map[string]swarmObject, error) {
	have, err := objectsNamed(ctx, cli, kind, names)
	if err != nil {
		return nil, err
	}
	for _, name := range slices.Sorted(maps.Keys(have)) {
		if !agents.OwnedStackObject(have[name].labels, stack) {
			return nil, fmt.Errorf("%w: %s %s was not created by Dockmesh for stack %s", agents.ErrSwarmWriteRefused, kind, name, stack)
		}
	}
	return have, nil
}

func removeObjects(ctx context.Context, cli API, kind string, names []string, have map[string]swarmObject) []agents.SwarmWriteResult {
	out := []agents.SwarmWriteResult{}
	for _, name := range names {
		o, ok := have[name]
		if !ok {
			out = append(out, agents.SwarmWriteResult{Name: name, Action: agents.SwarmActionMissing})
			continue
		}
		r := agents.SwarmWriteResult{Name: name, ID: o.id, Action: agents.SwarmActionRemoved}
		if err := removeObject(ctx, cli, kind, o.id); err != nil {
			r = failed(ctx, name, o.id, err)
		}
		out = append(out, r)
	}
	return out
}

// settling reports the update states during which a service may still run
// tasks of a spec older than its previous one.
func settling(s swarm.Service) bool {
	if s.UpdateStatus == nil {
		return false
	}
	switch s.UpdateStatus.State {
	case swarm.UpdateStateUpdating, swarm.UpdateStateRollbackStarted, swarm.UpdateStatePaused, swarm.UpdateStateRollbackPaused:
		return true
	}
	return false
}

// CollectObjects removes the secrets and configs Dockmesh created for a
// stack that no service references in its current or previous spec.
// Keeping what a previous spec names keeps Swarm's own rollback working:
// its in-use check looks at the current spec only.
func CollectObjects(ctx context.Context, cli API, req agents.SwarmObjectsGCReq) (agents.SwarmObjectsGCResp, error) {
	ctx, cancel := context.WithTimeout(ctx, agents.SwarmGCWait)
	defer cancel()
	if err := req.Validate(); err != nil {
		return agents.SwarmObjectsGCResp{}, err
	}
	if err := requireManager(ctx, cli); err != nil {
		return agents.SwarmObjectsGCResp{}, err
	}
	out := agents.SwarmObjectsGCResp{Secrets: []agents.SwarmWriteResult{}, Configs: []agents.SwarmWriteResult{}}
	svcs, err := cli.ServiceList(ctx, client.ServiceListOptions{})
	if err != nil {
		return out, fmt.Errorf("list services: %w", err)
	}
	used := map[string]bool{}
	for _, s := range svcs.Items {
		if s.Spec.Labels[agents.LabelStackNamespace] == req.Stack && settling(s) {
			out.Busy = s.Spec.Name
			return out, nil
		}
		for _, spec := range []*swarm.ServiceSpec{&s.Spec, s.PreviousSpec} {
			if spec == nil || spec.TaskTemplate.ContainerSpec == nil {
				continue
			}
			for _, r := range spec.TaskTemplate.ContainerSpec.Secrets {
				if r != nil {
					used[agents.SwarmObjectSecret+"/"+r.SecretID] = true
				}
			}
			for _, r := range spec.TaskTemplate.ContainerSpec.Configs {
				if r != nil {
					used[agents.SwarmObjectConfig+"/"+r.ConfigID] = true
				}
			}
		}
	}
	keep := map[string]bool{}
	for _, n := range req.Keep {
		keep[n] = true
	}
	f := client.Filters{}.Add("label", agents.LabelStackNamespace+"="+req.Stack).Add("label", agents.LabelDockmeshObject+"="+agents.ObjectKindStack)
	for _, kind := range []string{agents.SwarmObjectSecret, agents.SwarmObjectConfig} {
		objs, err := listObjects(ctx, cli, kind, f)
		if err != nil {
			return out, err
		}
		slices.SortFunc(objs, func(a, b swarmObject) int { return cmp.Compare(a.name, b.name) })
		for _, o := range objs {
			if !agents.OwnedStackObject(o.labels, req.Stack) || keep[o.name] || used[kind+"/"+o.id] {
				continue
			}
			r := agents.SwarmWriteResult{Name: o.name, ID: o.id, Action: agents.SwarmActionRemoved}
			if err := removeOnce(ctx, cli, kind, o.id); err != nil {
				r = failed(ctx, o.name, o.id, err)
			}
			if kind == agents.SwarmObjectSecret {
				out.Secrets = append(out.Secrets, r)
			} else {
				out.Configs = append(out.Configs, r)
			}
		}
	}
	return out, nil
}

// removeOnce does not wait and retry: what fails is tried again on the
// next collect.
func removeOnce(ctx context.Context, cli API, kind, id string) error {
	var err error
	if kind == agents.SwarmObjectSecret {
		_, err = cli.SecretRemove(ctx, id, client.SecretRemoveOptions{})
	} else {
		_, err = cli.ConfigRemove(ctx, id, client.ConfigRemoveOptions{})
	}
	if cerrdefs.IsNotFound(err) {
		return nil
	}
	return err
}
