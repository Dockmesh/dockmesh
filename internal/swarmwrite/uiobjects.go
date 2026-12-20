package swarmwrite

import (
	"context"
	"fmt"
	"slices"

	"github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"

	"github.com/dockmesh/dockmesh/internal/agents"
)

// ObjectCreate creates one version of a secret or config of the cluster
// page. A name that exists in the Swarm is refused whoever owns it: Docker
// can't replace an object's data, and reusing one would keep a value the
// user did not enter.
func ObjectCreate(ctx context.Context, cli API, req agents.UIObjectCreateReq) (agents.UIObjectCreateResp, error) {
	ctx, cancel := context.WithTimeout(ctx, networkTimeout)
	defer cancel()
	if err := agents.ValidateUIObjectCreate(req); err != nil {
		return agents.UIObjectCreateResp{}, err
	}
	if err := requireManager(ctx, cli); err != nil {
		return agents.UIObjectCreateResp{}, err
	}
	// The bare name too: a stack referencing it as external would switch
	// to this object on its next deploy.
	key := req.Labels[agents.LabelDockmeshKey]
	have, err := objectsNamed(ctx, cli, req.Kind, []string{req.Name, key})
	if err != nil {
		return agents.UIObjectCreateResp{}, err
	}
	for _, n := range []string{req.Name, key} {
		if _, ok := have[n]; ok {
			return agents.UIObjectCreateResp{}, fmt.Errorf("%w: a %s named %s exists", agents.ErrSwarmWriteRefused, req.Kind, n)
		}
	}
	r := createObject(ctx, cli, req)
	if r.Action != agents.SwarmActionCreated {
		return agents.UIObjectCreateResp{}, fmt.Errorf("create %s: %s", req.Kind, r.Error)
	}
	return agents.UIObjectCreateResp{ID: r.ID, Name: req.Name}, nil
}

// ObjectRemove removes one version of a secret or config of the cluster
// page. It must carry the cluster page's labels and no service may name it
// in its current or previous spec: Docker checks only the current one, and
// a rollback to the previous spec would fail without it.
func ObjectRemove(ctx context.Context, cli API, req agents.UIObjectRemoveReq) (agents.UIObjectRemoveResp, error) {
	ctx, cancel := context.WithTimeout(ctx, networkTimeout)
	defer cancel()
	if err := req.Validate(); err != nil {
		return agents.UIObjectRemoveResp{}, err
	}
	if err := requireManager(ctx, cli); err != nil {
		return agents.UIObjectRemoveResp{}, err
	}
	have, err := objectsNamed(ctx, cli, req.Kind, []string{req.Name})
	if err != nil {
		return agents.UIObjectRemoveResp{}, err
	}
	o, ok := have[req.Name]
	if !ok || o.id != req.ID {
		return agents.UIObjectRemoveResp{Result: agents.SwarmWriteResult{Name: req.Name, ID: req.ID, Action: agents.SwarmActionMissing}}, nil
	}
	if o.labels[agents.LabelDockmeshObject] != agents.ObjectKindUI || !agents.IsUIObjectVersionOf(o.name, o.labels[agents.LabelDockmeshKey]) {
		return agents.UIObjectRemoveResp{}, fmt.Errorf("%w: %s %s was not created on the cluster page", agents.ErrSwarmWriteRefused, req.Kind, req.Name)
	}
	users, err := objectUsers(ctx, cli, req.Kind, o.id)
	if err != nil {
		return agents.UIObjectRemoveResp{}, err
	}
	if len(users) > 0 {
		return agents.UIObjectRemoveResp{}, fmt.Errorf("%w: %s %s is in use by %d service(s)", agents.ErrSwarmWriteRefused, req.Kind, req.Name, len(users))
	}
	r := agents.SwarmWriteResult{Name: o.name, ID: o.id, Action: agents.SwarmActionRemoved}
	if err := removeObject(ctx, cli, req.Kind, o.id, objectRemoveTries); err != nil {
		r = failed(ctx, o.name, o.id, err)
	}
	return agents.UIObjectRemoveResp{Result: r}, nil
}

// objectUsers names the services whose current or previous spec
// references the secret or config id.
func objectUsers(ctx context.Context, cli API, kind, id string) ([]string, error) {
	svcs, err := cli.ServiceList(ctx, client.ServiceListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list services: %w", err)
	}
	var out []string
	for _, s := range svcs.Items {
		for _, spec := range []*swarm.ServiceSpec{&s.Spec, s.PreviousSpec} {
			if spec != nil && specUses(spec, kind, id) && !slices.Contains(out, s.Spec.Name) {
				out = append(out, s.Spec.Name)
			}
		}
	}
	slices.Sort(out)
	return out, nil
}

func specUses(spec *swarm.ServiceSpec, kind, id string) bool {
	cs := spec.TaskTemplate.ContainerSpec
	if cs == nil {
		return false
	}
	if kind == agents.SwarmObjectSecret {
		return slices.ContainsFunc(cs.Secrets, func(r *swarm.SecretReference) bool { return r != nil && r.SecretID == id })
	}
	return slices.ContainsFunc(cs.Configs, func(r *swarm.ConfigReference) bool { return r != nil && r.ConfigID == id })
}
