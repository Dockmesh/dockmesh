package backup

import (
	"context"
	"errors"
	"fmt"

	"github.com/dockmesh/dockmesh/internal/clusters"
	"github.com/dockmesh/dockmesh/internal/host"
)

// NewClusterFacts reads cluster plans through the cluster's manager and
// the agents of its member hosts.
func NewClusterFacts(cl *clusters.Service, reg *host.Registry) clusterFacts {
	return &registryFacts{cl: cl, reg: reg}
}

type registryFacts struct {
	cl  *clusters.Service
	reg *host.Registry
}

// errTruncated refuses a plan from a list the manager cut short: a copy on
// a node only the missing part names would go unnoticed.
var errTruncated = errors.New("the Swarm has more services or tasks than one answer holds")

func (f *registryFacts) Snapshot(ctx context.Context, clusterID, stack string) (clusterSnapshot, error) {
	var out clusterSnapshot
	c, err := f.cl.Get(ctx, clusterID)
	if err != nil {
		return out, err
	}
	for nodeID, hostID := range clusters.HostOfNode(c) {
		out.Members = append(out.Members, clusterMember{HostID: hostID, NodeID: nodeID})
	}
	rh, err := f.cl.ReadHost(ctx, clusterID)
	if err != nil {
		return out, err
	}
	if out.Nodes, err = f.reg.SwarmNodes(ctx, rh); err != nil {
		return out, fmt.Errorf("list nodes: %w", err)
	}
	svcs, err := f.reg.SwarmServices(ctx, rh)
	if err != nil {
		return out, fmt.Errorf("list services: %w", err)
	}
	if svcs.Truncated {
		return out, errTruncated
	}
	for _, s := range svcs.Services {
		if stack != "" && s.Stack != stack {
			continue
		}
		d, err := f.reg.SwarmService(ctx, rh, s.ID)
		if err != nil {
			return out, fmt.Errorf("inspect service %s: %w", s.Name, err)
		}
		cs := clusterService{ID: s.ID, Name: s.Name, Mode: s.Mode, Stack: s.Stack, Replicas: s.Replicas, Constraints: s.Constraints}
		for _, m := range d.Mounts {
			if m.Type == "volume" && m.Source != "" {
				cs.Volumes = append(cs.Volumes, m.Source)
			}
		}
		out.Services = append(out.Services, cs)
	}
	tasks, err := f.reg.SwarmTasks(ctx, rh, "")
	if err != nil {
		return out, fmt.Errorf("list tasks: %w", err)
	}
	if tasks.Truncated {
		return out, errTruncated
	}
	out.Tasks = tasks.Tasks
	return out, nil
}

func (f *registryFacts) Volume(ctx context.Context, hostID, name string) (volumeFact, error) {
	h, err := f.reg.Pick(hostID)
	if err != nil {
		return volumeFact{}, err
	}
	// A run can't read through a host that waits for setup, so the plan
	// must not count on it either.
	if sc, ok := h.(host.SetupChecker); ok {
		if err := sc.SetupError(ctx); err != nil {
			return volumeFact{}, err
		}
	}
	v, err := h.InspectVolume(ctx, name)
	if host.VolumeMissing(err) {
		return volumeFact{}, errVolumeAbsent
	}
	if err != nil {
		return volumeFact{}, err
	}
	return volumeFact{Driver: v.Driver, Options: v.Options}, nil
}

func (f *registryFacts) CreateVolume(ctx context.Context, hostID, name, driver string, labels map[string]string) error {
	h, err := f.reg.Pick(hostID)
	if err != nil {
		return err
	}
	_, err = h.CreateVolume(ctx, name, driver, labels)
	return err
}
