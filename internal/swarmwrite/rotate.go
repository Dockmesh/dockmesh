package swarmwrite

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"

	"github.com/dockmesh/dockmesh/internal/agents"
)

// SwitchRefs points one service's references to older versions of a
// secret or config of the cluster page at its new version, keeping each
// reference's target, uid, gid and mode, and lets Swarm roll the service
// out by its update_config. Only labels of the cluster page's object are
// followed, so no other secret or config of the service changes. A
// service of a Dockmesh stack is only switched while it runs the spec the
// server computed the new spec hash from.
func SwitchRefs(ctx context.Context, cli API, req agents.SwarmServiceRefsReq) (agents.SwarmWriteResult, error) {
	ctx, cancel := context.WithTimeout(ctx, networkTimeout)
	defer cancel()
	if err := req.Validate(); err != nil {
		return agents.SwarmWriteResult{}, err
	}
	if err := requireManager(ctx, cli); err != nil {
		return agents.SwarmWriteResult{}, err
	}
	found, err := servicesNamed(ctx, cli, []string{req.Service})
	if err != nil {
		return agents.SwarmWriteResult{}, err
	}
	cur, ok := found[req.Service]
	switch {
	case !ok || cur.ID != req.ServiceID:
		return agents.SwarmWriteResult{}, fmt.Errorf("%w: service %s is gone or was replaced", agents.ErrSwarmWriteRefused, req.Service)
	case req.Stack != "" && !ownedService(cur, req.Stack):
		return agents.SwarmWriteResult{}, fmt.Errorf("%w: service %s was not deployed by Dockmesh for stack %s", agents.ErrSwarmWriteRefused, req.Service, req.Stack)
	case req.Stack == "" && cur.Spec.Labels[agents.LabelSpecHash] != "":
		return agents.SwarmWriteResult{}, fmt.Errorf("%w: service %s belongs to a Dockmesh stack", agents.ErrSwarmWriteRefused, req.Service)
	case req.Version != 0 && cur.Version.Index != req.Version:
		return agents.SwarmWriteResult{Name: req.Service, ID: cur.ID, Action: agents.SwarmActionBusy, Error: "the service changed meanwhile; try again"}, nil
	}
	if settling(cur) {
		return agents.SwarmWriteResult{Name: req.Service, ID: cur.ID, Action: agents.SwarmActionBusy, Error: "the service's update is not finished"}, nil
	}
	from, err := versionIDs(ctx, cli, req)
	if err != nil {
		return agents.SwarmWriteResult{}, err
	}
	spec, changed := SwitchedSpec(cur.Spec, req.Kind, from, req.ToID, req.ToName)
	if !changed {
		return agents.SwarmWriteResult{Name: req.Service, ID: cur.ID, Action: agents.SwarmActionUnchanged}, nil
	}
	if req.SpecHash != "" {
		spec.Labels = maps.Clone(spec.Labels)
		spec.Labels[agents.LabelSpecHash] = req.SpecHash
	}
	res, err := cli.ServiceUpdate(ctx, cur.ID, client.ServiceUpdateOptions{Version: cur.Version, Spec: spec})
	if err != nil {
		return failed(ctx, req.Service, cur.ID, err), nil
	}
	return agents.SwarmWriteResult{Name: req.Service, ID: cur.ID, Action: agents.SwarmActionUpdated, Warnings: res.Warnings}, nil
}

// versionIDs checks that the new version and the old ones of the request
// are versions of the cluster page's object Key, and returns the old ids
// the Swarm still has.
func versionIDs(ctx context.Context, cli API, req agents.SwarmServiceRefsReq) (map[string]bool, error) {
	all, err := listObjects(ctx, cli, req.Kind, client.Filters{}.Add("label", agents.LabelDockmeshKey+"="+req.Key))
	if err != nil {
		return nil, err
	}
	ours := func(o swarmObject) bool {
		return agents.OwnedUIObject(o.labels, req.Key) && agents.IsUIObjectVersionOf(o.name, req.Key) && o.name != req.Key
	}
	if !slices.ContainsFunc(all, func(o swarmObject) bool { return o.id == req.ToID && o.name == req.ToName && ours(o) }) {
		return nil, fmt.Errorf("%w: %s %s is not in the Swarm", agents.ErrSwarmWriteRefused, req.Kind, req.ToName)
	}
	from := map[string]bool{}
	for _, id := range req.FromIDs {
		i := slices.IndexFunc(all, func(o swarmObject) bool { return o.id == id })
		if i < 0 {
			continue
		}
		if !ours(all[i]) {
			return nil, fmt.Errorf("%w: %s %s is not a version of %s", agents.ErrSwarmWriteRefused, req.Kind, all[i].name, req.Key)
		}
		from[id] = true
	}
	return from, nil
}

// SwitchedSpec is spec with every reference to an id in from pointed at
// the new version. A reference to the new version that is already there
// under the same target is not added twice.
func SwitchedSpec(spec swarm.ServiceSpec, kind string, from map[string]bool, toID, toName string) (swarm.ServiceSpec, bool) {
	cs := spec.TaskTemplate.ContainerSpec
	if cs == nil || len(from) == 0 {
		return spec, false
	}
	c := *cs
	changed := false
	if kind == agents.SwarmObjectSecret {
		c.Secrets = nil
		for _, r := range cs.Secrets {
			if r != nil && from[r.SecretID] {
				x := *r
				x.SecretID, x.SecretName = toID, toName
				r, changed = &x, true
			}
			if r != nil && r.SecretID == toID && slices.ContainsFunc(c.Secrets, func(y *swarm.SecretReference) bool {
				return y != nil && y.SecretID == toID && sameSecretFile(y.File, r.File)
			}) {
				continue
			}
			c.Secrets = append(c.Secrets, r)
		}
	} else {
		c.Configs = nil
		for _, r := range cs.Configs {
			if r != nil && from[r.ConfigID] {
				x := *r
				x.ConfigID, x.ConfigName = toID, toName
				r, changed = &x, true
			}
			if r != nil && r.ConfigID == toID && slices.ContainsFunc(c.Configs, func(y *swarm.ConfigReference) bool {
				return y != nil && y.ConfigID == toID && sameConfigFile(y.File, r.File)
			}) {
				continue
			}
			c.Configs = append(c.Configs, r)
		}
	}
	if !changed {
		return spec, false
	}
	spec.TaskTemplate.ContainerSpec = &c
	return spec, true
}

func sameSecretFile(a, b *swarm.SecretReferenceFileTarget) bool {
	return a == nil && b == nil || a != nil && b != nil && a.Name == b.Name
}

func sameConfigFile(a, b *swarm.ConfigReferenceFileTarget) bool {
	return a == nil && b == nil || a != nil && b != nil && a.Name == b.Name
}
