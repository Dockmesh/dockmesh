package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"

	"github.com/dockmesh/dockmesh/internal/agents"
)

// ErrHookTask fails a cluster run whose hooks can't all be placed in a
// running task on a node with an agent; no hook has run then.
var ErrHookTask = errors.New("a hook of the job can't run")

// ownImagePrefix marks images of Dockmesh's own containers (server, proxy,
// agent), whose data includes the keys of the whole install.
const ownImagePrefix = "ghcr.io/dockmesh/"

// hookTask is one container a cluster hook runs in.
type hookTask struct {
	Hook   Hook
	HostID string
	Node   string
}

// clusterHooks resolves each hook's service to the running tasks it runs
// in: every task on a node whose copy of a node-local volume of that
// service is in the plan, so each copy gets its own dump; otherwise the
// task with the lowest slot. A task on a node without agent fails the
// whole list. A hook of a replicated service scaled to 0 is skipped: its
// data is at rest. skipped says which hooks were left out.
func clusterHooks(hooks []Hook, plan *ClusterPlan, snap clusterSnapshot) (out []hookTask, skipped []string, err error) {
	names := nodeNames(snap.Nodes)
	hostOf := map[string]string{}
	for _, m := range snap.Members {
		hostOf[m.NodeID] = m.HostID
	}
	for _, h := range hooks {
		svc, ok := hookService(h.Service, plan.Stack, snap.Services)
		if !ok {
			return nil, nil, fmt.Errorf("%w: service %s is not running on cluster %s", ErrHookTask, h.Service, plan.ClusterID)
		}
		// A volume job's scope is the volume, so its hooks only reach the
		// services that mount it.
		if plan.Stack == "" && !slices.ContainsFunc(plan.Volumes, func(pv PlanVolume) bool { return slices.Contains(pv.Services, svc.Name) }) {
			return nil, nil, fmt.Errorf("%w: service %s does not mount the job's volume", ErrHookTask, svc.Name)
		}
		planned := map[string]bool{}
		for _, pv := range plan.Volumes {
			if pv.Class != ClassLocal || !slices.Contains(pv.Services, svc.Name) {
				continue
			}
			for _, c := range pv.Copies {
				planned[c.NodeID] = true
			}
		}
		var tasks []agents.SwarmTask
		for _, t := range snap.Tasks {
			if t.ServiceID == svc.ID && t.State == "running" && t.DesiredState == "running" && t.ContainerID != "" && t.NodeID != "" {
				tasks = append(tasks, t)
			}
		}
		sort.Slice(tasks, func(i, j int) bool {
			if tasks[i].Slot != tasks[j].Slot {
				return tasks[i].Slot < tasks[j].Slot
			}
			return names.of(tasks[i].NodeID) < names.of(tasks[j].NodeID)
		})
		if len(planned) > 0 {
			tasks = slices.DeleteFunc(tasks, func(t agents.SwarmTask) bool { return !planned[t.NodeID] })
		} else if len(tasks) > 1 {
			tasks = tasks[:1]
		}
		if len(tasks) == 0 && svc.Mode == "replicated" && svc.Replicas != nil && *svc.Replicas == 0 {
			skipped = append(skipped, fmt.Sprintf("service %s has 0 replicas, so its hook %q was skipped", svc.Name, strings.Join(h.Cmd, " ")))
			continue
		}
		if len(tasks) == 0 {
			return nil, nil, fmt.Errorf("%w: service %s has no running task on a node whose data is backed up", ErrHookTask, svc.Name)
		}
		for _, t := range tasks {
			if strings.HasPrefix(t.Image, ownImagePrefix) {
				return nil, nil, fmt.Errorf("%w: service %s runs a Dockmesh image; hooks don't run in Dockmesh's own containers", ErrHookTask, svc.Name)
			}
			if hostOf[t.NodeID] == "" {
				return nil, nil, fmt.Errorf("%w: service %s runs on node %s, which has no Dockmesh agent", ErrHookTask, svc.Name, names.of(t.NodeID))
			}
			out = append(out, hookTask{
				Hook:   Hook{Service: svc.Name, Container: t.ContainerID, Cmd: h.Cmd},
				HostID: hostOf[t.NodeID],
				Node:   names.of(t.NodeID),
			})
		}
	}
	return out, skipped, nil
}

// hookService finds the service a hook names, by its full Swarm name or,
// for a stack job, by its name in the compose file.
func hookService(name, stack string, svcs []clusterService) (clusterService, bool) {
	for _, s := range svcs {
		if s.Name == name || (stack != "" && s.Name == stack+"_"+name) {
			return s, true
		}
	}
	return clusterService{}, false
}

// clusterHookHost runs each resolved hook through the agent of its task's
// node; containers are looked up by the id clusterHooks put in the hook.
type clusterHookHost struct {
	hosts map[string]hostBackupTarget
}

func (c clusterHookHost) ContainerExec(ctx context.Context, container string, cmd []string) ([]byte, int, error) {
	h, ok := c.hosts[container]
	if !ok {
		return nil, -1, fmt.Errorf("no node known for container %s", container)
	}
	return h.ContainerExec(ctx, container, cmd)
}

var errHookHostOnly = errors.New("cluster hook host only runs hooks")

func (clusterHookHost) VolumeTar(context.Context, string) (io.ReadCloser, error) {
	return nil, errHookHostOnly
}

func (clusterHookHost) VolumeImport(context.Context, string, io.Reader, bool, int64) error {
	return errHookHostOnly
}

func (clusterHookHost) VolumeInUse(context.Context, string) ([]string, error) {
	return nil, errHookHostOnly
}
