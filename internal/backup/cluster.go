package backup

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/docker"
)

// Volume classes of a cluster plan: shared storage is one data set behind
// a volume object on several nodes; a local volume has its own data on
// every node it exists on.
const (
	ClassShared = "shared"
	ClassLocal  = "local"
)

// Blocker codes of a cluster plan. Any blocker fails the run before
// anything is written.
const (
	BlockNodeWithoutAgent = "node_without_agent"
	BlockAgentOffline     = "agent_offline"
	BlockVolumeMissing    = "volume_missing"
)

// ClusterPlan says where every volume of a cluster job's source lives and
// which copies a run archives.
type ClusterPlan struct {
	ClusterID string        `json:"cluster_id"`
	Stack     string        `json:"stack,omitempty"`
	Volumes   []PlanVolume  `json:"volumes"`
	Warnings  []string      `json:"warnings"`
	Blockers  []PlanBlocker `json:"blockers"`
}

// PlanVolume is one volume with the services that mount it and the
// copies a run reads.
type PlanVolume struct {
	Name     string     `json:"name"`
	Class    string     `json:"class"`
	Services []string   `json:"services"`
	Copies   []PlanCopy `json:"copies"`

	serviceIDs []string
}

// PlanCopy is the copy of a volume on one node, read through HostID.
type PlanCopy struct {
	NodeID   string `json:"node_id"`
	NodeName string `json:"node_name"`
	HostID   string `json:"host_id"`
	Entry    string `json:"entry"`
}

// PlanBlocker is why a run can't back up a volume completely.
type PlanBlocker struct {
	Code     string `json:"code"`
	Volume   string `json:"volume"`
	NodeID   string `json:"node_id,omitempty"`
	NodeName string `json:"node_name,omitempty"`
	Message  string `json:"message"`
}

// ErrPlanBlocked fails a cluster run whose plan has blockers.
var ErrPlanBlocked = errors.New("not every copy of the job's volumes can be backed up")

// errVolumeAbsent is what clusterFacts.Volume answers for a volume that
// doesn't exist on the host.
var errVolumeAbsent = errors.New("volume does not exist on this host")

type clusterMember struct {
	HostID string
	NodeID string
}

type clusterService struct {
	ID          string
	Name        string
	Mode        string
	Stack       string
	Volumes     []string
	Constraints []string
}

// clusterSnapshot is the Swarm's state as one manager reports it, plus the
// cluster's member hosts.
type clusterSnapshot struct {
	Members  []clusterMember
	Nodes    []agents.SwarmNode
	Services []clusterService
	Tasks    []agents.SwarmTask
}

type volumeFact struct {
	Driver  string
	Options map[string]string
	Labels  map[string]string
}

// clusterFacts reads what a cluster plan is built from.
type clusterFacts interface {
	// Snapshot reads the cluster's nodes, the services of stack (every
	// service when stack is empty) with the volumes they mount, and tasks.
	Snapshot(ctx context.Context, clusterID, stack string) (clusterSnapshot, error)
	// Volume inspects volume name on a member host; errVolumeAbsent when
	// it doesn't exist there.
	Volume(ctx context.Context, hostID, name string) (volumeFact, error)
	// CreateVolume creates volume name on a member host.
	CreateVolume(ctx context.Context, hostID, name, driver string, labels map[string]string) error
}

// volumeSpec is a volume as the stack's compose file declares it; Driver
// is empty when the file doesn't say (and for volume jobs).
type volumeSpec struct {
	Name       string
	Driver     string
	DriverOpts map[string]string
}

// nodeIDPattern holds Swarm node ids; they become archive entry names.
var nodeIDPattern = regexp.MustCompile(`^[A-Za-z0-9]{1,64}$`)

// sharedTypes are the driver_opts types of the local driver that mount
// network storage.
var sharedTypes = map[string]bool{"nfs": true, "nfs4": true, "cifs": true, "smb3": true}

func sharedDriver(driver string, opts map[string]string) bool {
	if driver != "" && driver != "local" {
		return true
	}
	return sharedTypes[strings.ToLower(opts["type"])]
}

// stackVolumeSpecs reads the named volumes of a stack's compose file with
// the names Swarm gives them.
func stackVolumeSpecs(ctx context.Context, dir, stack string, env stackEnv) ([]volumeSpec, error) {
	vols, err := compose.LoadVolumes(ctx, dir, stack, env.Env, env.Override)
	if err != nil {
		return nil, fmt.Errorf("parse compose to find the stack's volumes: %w", err)
	}
	out := make([]volumeSpec, 0, len(vols))
	for key, v := range vols {
		name := v.Name
		if name == "" {
			name = stack + "_" + key
		}
		out = append(out, volumeSpec{Name: name, Driver: v.Driver, DriverOpts: v.DriverOpts})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// copyEntry names a copy's entry in the archive. Node-local copies carry
// the node id: hostnames can change and repeat.
func copyEntry(volume, class, nodeID string) string {
	if class == ClassShared {
		return "volumes/" + volume + ".tar.gz"
	}
	return "volumes/" + volume + "@" + nodeID + ".tar.gz"
}

// presentCopy is a volume object found on a member host.
type presentCopy struct {
	member clusterMember
	fact   volumeFact
}

// planCluster resolves where every volume in specs lives: shared storage
// is read once, through a node that runs a task if one has an agent; a
// node-local volume is read on every node that has it. A copy that can't
// be read (node without agent, agent offline) or a volume that exists
// nowhere is a blocker.
//
// With mounted set, only volumes a service of the cluster mounts are
// planned: a volume job on a cluster must not reach the other volumes of
// its member hosts, which a cluster scope does not cover.
func planCluster(ctx context.Context, facts clusterFacts, clusterID, stack string, specs []volumeSpec, shared []string, mounted bool) (*ClusterPlan, clusterSnapshot, error) {
	snap, err := facts.Snapshot(ctx, clusterID, stack)
	if err != nil {
		return nil, snap, fmt.Errorf("read cluster %s: %w", clusterID, err)
	}
	for _, m := range snap.Members {
		if !nodeIDPattern.MatchString(m.NodeID) {
			return nil, snap, fmt.Errorf("cluster %s reports an invalid node id %q", clusterID, m.NodeID)
		}
	}
	seen := map[string]bool{}
	for _, spec := range specs {
		if err := docker.CheckVolumeName(spec.Name); err != nil {
			return nil, snap, fmt.Errorf("volume %q: %w", spec.Name, err)
		}
		if seen[spec.Name] {
			return nil, snap, fmt.Errorf("volume %s is declared twice", spec.Name)
		}
		seen[spec.Name] = true
	}
	plan := &ClusterPlan{ClusterID: clusterID, Stack: stack, Volumes: []PlanVolume{}, Warnings: []string{}, Blockers: []PlanBlocker{}}
	names := nodeNames(snap.Nodes)
	hostOf := map[string]string{}
	for _, m := range snap.Members {
		hostOf[m.NodeID] = m.HostID
	}
	members := slices.Clone(snap.Members)
	sort.Slice(members, func(i, j int) bool { return names.of(members[i].NodeID) < names.of(members[j].NodeID) })
	users := map[string][]clusterService{}
	for _, svc := range snap.Services {
		for _, v := range svc.Volumes {
			users[v] = append(users[v], svc)
		}
	}
	for _, spec := range specs {
		pv := PlanVolume{Name: spec.Name, Services: []string{}, Copies: []PlanCopy{}}
		for _, svc := range users[spec.Name] {
			pv.Services = append(pv.Services, svc.Name)
			pv.serviceIDs = append(pv.serviceIDs, svc.ID)
		}
		if mounted && len(pv.serviceIDs) == 0 {
			plan.Blockers = append(plan.Blockers, PlanBlocker{Code: BlockVolumeMissing, Volume: spec.Name,
				Message: fmt.Sprintf("volume %s is not used by any service on cluster %s", spec.Name, clusterID)})
			plan.Volumes = append(plan.Volumes, pv)
			continue
		}
		var present []presentCopy
		offline := map[string]error{}
		for _, m := range members {
			f, err := facts.Volume(ctx, m.HostID, spec.Name)
			switch {
			case errors.Is(err, errVolumeAbsent):
			case err != nil:
				offline[m.NodeID] = err
			default:
				present = append(present, presentCopy{member: m, fact: f})
			}
		}
		created, running := taskNodes(snap.Tasks, pv.serviceIDs)
		class, warn := classify(spec, present, slices.Contains(shared, spec.Name))
		if warn != "" {
			plan.Warnings = append(plan.Warnings, warn)
		}
		pv.Class = class
		block := func(code, nodeID, msg string) {
			plan.Blockers = append(plan.Blockers, PlanBlocker{Code: code, Volume: spec.Name, NodeID: nodeID, NodeName: names.of(nodeID), Message: msg})
		}
		if class == ClassShared {
			if len(present) > 0 {
				pick := present[0]
				for _, p := range present {
					if running[p.member.NodeID] {
						pick = p
						break
					}
				}
				pv.Copies = append(pv.Copies, PlanCopy{
					NodeID: pick.member.NodeID, NodeName: names.of(pick.member.NodeID), HostID: pick.member.HostID,
					Entry: copyEntry(spec.Name, class, ""),
				})
			} else {
				blockUnread(block, spec.Name, created, hostOf, offline, names)
			}
		} else {
			for _, p := range present {
				pv.Copies = append(pv.Copies, PlanCopy{
					NodeID: p.member.NodeID, NodeName: names.of(p.member.NodeID), HostID: p.member.HostID,
					Entry: copyEntry(spec.Name, class, p.member.NodeID),
				})
			}
			for _, nodeID := range sortedKeys(created) {
				if hostOf[nodeID] == "" {
					block(BlockNodeWithoutAgent, nodeID, noAgentMessage(spec.Name, names.of(nodeID)))
				} else if err := offline[nodeID]; err != nil {
					block(BlockAgentOffline, nodeID, fmt.Sprintf("volume %s may have a copy on node %s, whose agent can't be reached: %s", spec.Name, names.of(nodeID), err))
				}
			}
			for _, nodeID := range sortedKeys(offline) {
				if !created[nodeID] {
					plan.Warnings = append(plan.Warnings, fmt.Sprintf("the agent of node %s can't be reached; no task of the services mounting %s is known to have run there", names.of(nodeID), spec.Name))
				}
			}
			if len(pv.Copies) == 0 && !blockedOn(plan.Blockers, spec.Name) {
				blockUnread(block, spec.Name, created, hostOf, offline, names)
			}
			if len(pv.Copies) > 1 {
				for _, svc := range users[spec.Name] {
					if svc.Mode == "replicated" || svc.Mode == "global" {
						plan.Warnings = append(plan.Warnings, fmt.Sprintf("Service %s has tasks on several nodes with the local volume %s: each node has its own copy (%d copies). Use shared storage or a placement constraint.", svc.Name, spec.Name, len(pv.Copies)))
					}
				}
			}
		}
		plan.Volumes = append(plan.Volumes, pv)
	}
	return plan, snap, nil
}

// blockUnread records why a volume with no readable copy can't be backed
// up: a node without agent or with an offline agent ran its tasks, or it
// was never created.
func blockUnread(block func(code, nodeID, msg string), volume string, created map[string]bool, hostOf map[string]string, offline map[string]error, names nodeNameMap) {
	for _, nodeID := range sortedKeys(created) {
		if hostOf[nodeID] == "" {
			block(BlockNodeWithoutAgent, nodeID, noAgentMessage(volume, names.of(nodeID)))
			return
		}
	}
	if keys := sortedKeys(offline); len(keys) > 0 {
		block(BlockAgentOffline, keys[0], fmt.Sprintf("volume %s can't be read: the agent of node %s can't be reached: %s", volume, names.of(keys[0]), offline[keys[0]]))
		return
	}
	block(BlockVolumeMissing, "", fmt.Sprintf("volume %s does not exist on any node yet; start the services that use it, then run the backup again", volume))
}

func noAgentMessage(volume, node string) string {
	return fmt.Sprintf("volume %s has data on node %s, which has no Dockmesh agent; install the agent on %s (Hosts → Add host) so it can be backed up", volume, node, node)
}

func blockedOn(list []PlanBlocker, volume string) bool {
	for _, b := range list {
		if b.Volume == volume {
			return true
		}
	}
	return false
}

// classify decides whether a volume is shared storage. The compose file's
// driver wins; without one, the driver the nodes report. A shared volume
// whose nodes disagree on driver or options is treated as node-local.
func classify(spec volumeSpec, present []presentCopy, override bool) (string, string) {
	if override {
		return ClassShared, ""
	}
	driver, opts := spec.Driver, spec.DriverOpts
	if driver == "" && len(present) > 0 {
		driver, opts = present[0].fact.Driver, present[0].fact.Options
	}
	if !sharedDriver(driver, opts) {
		return ClassLocal, ""
	}
	for _, p := range present[min(1, len(present)):] {
		if p.fact.Driver != present[0].fact.Driver || !maps.Equal(p.fact.Options, present[0].fact.Options) {
			return ClassLocal, fmt.Sprintf("volume %s has different driver options on nodes %s and %s; each node's copy is backed up", spec.Name, present[0].member.NodeID, p.member.NodeID)
		}
	}
	return ClassShared, ""
}

// taskNodes returns the nodes where a task of the services had a container
// (so the volume was created there) and those where one runs now.
func taskNodes(tasks []agents.SwarmTask, serviceIDs []string) (created, running map[string]bool) {
	created, running = map[string]bool{}, map[string]bool{}
	for _, t := range tasks {
		if t.NodeID == "" || !slices.Contains(serviceIDs, t.ServiceID) {
			continue
		}
		if t.ContainerID != "" {
			created[t.NodeID] = true
		}
		if t.State == "running" && t.DesiredState == "running" {
			running[t.NodeID] = true
		}
	}
	return created, running
}

// movedTasks names the tasks that run, after the backup, on a node whose
// copy of a node-local volume the run did not archive.
func movedTasks(plan *ClusterPlan, after clusterSnapshot) []string {
	names := nodeNames(after.Nodes)
	svcName := map[string]string{}
	for _, s := range after.Services {
		svcName[s.ID] = s.Name
	}
	var out []string
	for _, pv := range plan.Volumes {
		if pv.Class != ClassLocal {
			continue
		}
		had := map[string]bool{}
		var from []string
		for _, c := range pv.Copies {
			had[c.NodeID] = true
			from = append(from, c.NodeName)
		}
		for _, t := range after.Tasks {
			if !slices.Contains(pv.serviceIDs, t.ServiceID) || t.NodeID == "" || had[t.NodeID] {
				continue
			}
			if t.State != "running" || t.DesiredState != "running" {
				continue
			}
			had[t.NodeID] = true
			svc := svcName[t.ServiceID]
			if svc == "" {
				svc = t.ServiceID
			}
			out = append(out, fmt.Sprintf("A task of service %s moved to node %s during the backup. The archive holds the copy of %s from %s; %s now has a new copy that is not in this backup.",
				svc, names.of(t.NodeID), pv.Name, strings.Join(from, ", "), names.of(t.NodeID)))
		}
	}
	return out
}

type nodeNameMap map[string]string

func nodeNames(nodes []agents.SwarmNode) nodeNameMap {
	out := nodeNameMap{}
	for _, n := range nodes {
		out[n.ID] = n.Hostname
	}
	return out
}

// of names a node by its hostname, or its id when the Swarm reports none.
func (m nodeNameMap) of(id string) string {
	if n := m[id]; n != "" {
		return n
	}
	return id
}

func sortedKeys[V any](m map[string]V) []string {
	return slices.Sorted(maps.Keys(m))
}

// planCopies is what a run records about its plan before streaming.
func planCopies(plan *ClusterPlan) []RunCopy {
	var out []RunCopy
	for _, pv := range plan.Volumes {
		for _, c := range pv.Copies {
			out = append(out, RunCopy{Volume: pv.Name, Class: pv.Class, NodeID: c.NodeID, NodeName: c.NodeName, HostID: c.HostID, Entry: c.Entry})
		}
	}
	return out
}

// blockerError joins the plan's blockers into the run's error.
func blockerError(plan *ClusterPlan) error {
	msgs := make([]string, 0, len(plan.Blockers))
	for _, b := range plan.Blockers {
		msgs = append(msgs, b.Message)
	}
	return fmt.Errorf("%w: %s", ErrPlanBlocked, strings.Join(msgs, "; "))
}
