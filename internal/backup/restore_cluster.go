package backup

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/operations"
)

// ClusterVolumeChoice picks, for one volume of a cluster run, the copy to
// restore and the node it goes to. Empty fields take the defaults of
// ClusterRestorePlan.
type ClusterVolumeChoice struct {
	Volume   string `json:"volume"`
	CopyNode string `json:"copy_node,omitempty"`
	Node     string `json:"node,omitempty"`
}

// ClusterRestorePlan says, per volume of a cluster run, which copy is
// restored to which node, and what stops the restore.
type ClusterRestorePlan struct {
	ClusterID string              `json:"cluster_id"`
	Stack     string              `json:"stack,omitempty"`
	Volumes   []RestoreVolumePlan `json:"volumes"`
	Nodes     []RestoreNode       `json:"nodes"`
}

// RestoreNode is a cluster node with a Dockmesh agent; only those can
// receive a restored volume.
type RestoreNode struct {
	NodeID   string `json:"node_id"`
	NodeName string `json:"node_name"`
	HostID   string `json:"host_id"`
}

// RestoreVolumePlan is one volume of a cluster restore.
type RestoreVolumePlan struct {
	Volume string    `json:"volume"`
	Dest   string    `json:"dest"`
	Class  string    `json:"class"`
	Copies []RunCopy `json:"copies"`
	// CopyNode is the node whose copy is restored; "" until picked.
	CopyNode string `json:"copy_node"`
	// Node is the node the volume is restored to; "" until picked.
	Node     string `json:"node"`
	NodeName string `json:"node_name,omitempty"`
	// Skipped says why the volume is left alone (a fixed name while
	// restoring as another stack).
	Skipped  string   `json:"skipped,omitempty"`
	Services []string `json:"services"`
	// Stack is the stack of the services that mount the volume.
	Stack string `json:"stack,omitempty"`
	// InUse names the services with a running task that sees the volume
	// on the picked node (any node for shared storage).
	InUse []string `json:"in_use"`
	// Exists says whether the volume object exists on the picked node;
	// a missing node-local volume is created before the import.
	Exists bool `json:"exists"`
	// Placement warns that no service is pinned to the picked node, and
	// Constraint is the line that pins it.
	Placement  string `json:"placement_warning,omitempty"`
	Constraint string `json:"constraint,omitempty"`
	// Problem is why the volume can't be restored with these choices.
	Problem string `json:"problem,omitempty"`

	hostID string
	stacks []string
}

// RestoredCopy reports where one volume of a cluster restore went.
type RestoredCopy struct {
	Volume   string `json:"volume"`
	From     string `json:"from_node,omitempty"`
	Node     string `json:"node"`
	NodeName string `json:"node_name"`
	Created  bool   `json:"created,omitempty"`
}

// ErrRestoreChoice refuses a cluster restore whose copy or node choices
// are missing or invalid.
var ErrRestoreChoice = errors.New("cluster restore needs a copy and a node for every volume")

// ServiceInUseError refuses restoring a volume that running Swarm tasks
// use: the restore doesn't scale services down by itself.
type ServiceInUseError struct {
	Volume   string
	Services []string
	Stack    string
}

func (e *ServiceInUseError) Error() string {
	return fmt.Sprintf("volume %s is used by running tasks of %s. Scale service %s to 0 first.",
		e.Volume, strings.Join(e.Services, ", "), e.Services[0])
}

// restoreProblems joins the problems of a plan into one ErrRestoreChoice.
func restoreProblems(plan *ClusterRestorePlan) error {
	var msgs []string
	for _, v := range plan.Volumes {
		if v.Problem != "" {
			msgs = append(msgs, v.Problem)
		}
	}
	if len(msgs) == 0 {
		return nil
	}
	return fmt.Errorf("%w: %s", ErrRestoreChoice, strings.Join(msgs, "; "))
}

// firstInUse returns the refusal for the first volume that running tasks
// use, or nil.
func firstInUse(plan *ClusterRestorePlan) error {
	for _, v := range plan.Volumes {
		if v.Skipped == "" && len(v.InUse) > 0 {
			return &ServiceInUseError{Volume: v.Dest, Services: v.InUse, Stack: v.Stack}
		}
	}
	return nil
}

// inspectFn looks up a volume on a member host: ok is false when it
// doesn't exist there.
type inspectFn func(ctx context.Context, hostID, name string) (volumeFact, bool, error)

// planClusterRestore decides per volume which copy goes to which node.
// Defaults: the copy of the node a service is pinned to, else the only
// copy; the pinned node, else the node of a running task, else the node
// the copy came from. Only nodes with an agent can receive a volume.
func planClusterRestore(ctx context.Context, clusterID, source, target string, stackRun bool, copies []RunCopy, snap clusterSnapshot, choices []ClusterVolumeChoice, inspect inspectFn) (*ClusterRestorePlan, error) {
	plan := &ClusterRestorePlan{ClusterID: clusterID, Volumes: []RestoreVolumePlan{}, Nodes: []RestoreNode{}}
	if stackRun {
		plan.Stack = target
	}
	names := nodeNames(snap.Nodes)
	hostOf := map[string]string{}
	for _, m := range snap.Members {
		hostOf[m.NodeID] = m.HostID
		plan.Nodes = append(plan.Nodes, RestoreNode{NodeID: m.NodeID, NodeName: names.of(m.NodeID), HostID: m.HostID})
	}
	sort.Slice(plan.Nodes, func(i, j int) bool { return plan.Nodes[i].NodeName < plan.Nodes[j].NodeName })
	byHostname := map[string]string{}
	for _, n := range snap.Nodes {
		byHostname[n.Hostname] = n.ID
	}

	var order []string
	byVolume := map[string][]RunCopy{}
	for _, c := range copies {
		if _, ok := byVolume[c.Volume]; !ok {
			order = append(order, c.Volume)
		}
		byVolume[c.Volume] = append(byVolume[c.Volume], c)
	}
	chosen := map[string]ClusterVolumeChoice{}
	for _, ch := range choices {
		if _, ok := byVolume[ch.Volume]; !ok {
			return nil, fmt.Errorf("%w: the backup holds no volume %s", ErrRestoreChoice, ch.Volume)
		}
		chosen[ch.Volume] = ch
	}

	for _, vol := range order {
		cs := byVolume[vol]
		v := RestoreVolumePlan{Volume: vol, Dest: vol, Class: cs[0].Class, Copies: cs, Services: []string{}, InUse: []string{}}
		if stackRun {
			v.Dest = stackVolumeName(source, target, vol)
			if v.Dest == vol && source != target {
				v.Skipped = fmt.Sprintf("volume %s has a fixed name and is not restored into the copy %s", vol, target)
				plan.Volumes = append(plan.Volumes, v)
				continue
			}
		}
		var users []clusterService
		foreign := false
		for _, svc := range snap.Services {
			if !slices.Contains(svc.Volumes, v.Dest) {
				continue
			}
			// A stack run must not write a volume another stack's services
			// use; the caller may have no access to that stack.
			if stackRun && svc.Stack != target {
				foreign = true
				continue
			}
			users = append(users, svc)
			v.Services = append(v.Services, svc.Name)
			if svc.Stack != "" && !slices.Contains(v.stacks, svc.Stack) {
				v.stacks = append(v.stacks, svc.Stack)
			}
		}
		if len(v.stacks) > 0 {
			v.Stack = v.stacks[0]
		}
		pinned := pinnedNode(users, byHostname)
		_, running := taskNodes(snap.Tasks, serviceIDs(users))
		ch := chosen[vol]

		switch {
		case ch.CopyNode != "":
			if !slices.ContainsFunc(cs, func(c RunCopy) bool { return c.NodeID == ch.CopyNode }) {
				return nil, fmt.Errorf("%w: the backup holds no copy of %s from node %s", ErrRestoreChoice, vol, names.of(ch.CopyNode))
			}
			v.CopyNode = ch.CopyNode
		case len(cs) == 1:
			v.CopyNode = cs[0].NodeID
		case pinned != "" && slices.ContainsFunc(cs, func(c RunCopy) bool { return c.NodeID == pinned }):
			v.CopyNode = pinned
		}

		switch {
		case ch.Node != "":
			if hostOf[ch.Node] == "" {
				return nil, fmt.Errorf("%w: node %s has no Dockmesh agent, so nothing can be restored to it", ErrRestoreChoice, names.of(ch.Node))
			}
			v.Node = ch.Node
		case pinned != "" && hostOf[pinned] != "":
			v.Node = pinned
		default:
			for _, n := range sortedKeys(running) {
				if hostOf[n] != "" {
					v.Node = n
					break
				}
			}
			if v.Node == "" && v.CopyNode != "" && hostOf[v.CopyNode] != "" {
				v.Node = v.CopyNode
			}
		}

		switch {
		case foreign:
			v.Problem = fmt.Sprintf("volume %s is also used by services outside stack %s; restore it from a backup of the volume instead", v.Dest, target)
		case v.CopyNode == "":
			v.Problem = fmt.Sprintf("volume %s has copies from several nodes; pick the one to restore", vol)
		case v.Node == "":
			v.Problem = fmt.Sprintf("pick the node to restore volume %s to", v.Dest)
		}
		if v.Node != "" {
			v.NodeName = names.of(v.Node)
			v.hostID = hostOf[v.Node]
			fact, ok, err := inspect(ctx, v.hostID, v.Dest)
			if err != nil {
				return nil, fmt.Errorf("volume %s on node %s: %w", v.Dest, v.NodeName, err)
			}
			v.Exists = ok
			if !ok && v.Problem == "" {
				v.Problem = missingVolumeProblem(ctx, v, snap.Members, inspect)
			} else if ok && v.Class == ClassLocal && agents.SharedVolumeDriver(fact.Driver, fact.Options) {
				v.Problem = fmt.Sprintf("volume %s on node %s is network storage now, but the backup holds a node-local copy; restore it by hand from the downloaded archive", v.Dest, v.NodeName)
			}
		}
		for _, svc := range users {
			for n := range taskNodesOf(snap.Tasks, svc.ID) {
				if v.Class == ClassShared || n == v.Node {
					v.InUse = append(v.InUse, svc.Name)
					break
				}
			}
		}
		if v.Class == ClassLocal && v.Node != "" && len(users) > 0 && pinned != v.Node {
			v.Constraint = "node.hostname == " + v.NodeName
			v.Placement = fmt.Sprintf("Service %s may start on another node and see an empty volume %s. Pin it to %s: deploy.placement.constraints: [%s]",
				users[0].Name, v.Dest, v.NodeName, v.Constraint)
		}
		plan.Volumes = append(plan.Volumes, v)
	}
	return plan, nil
}

// missingVolumeProblem says why a volume missing on the picked node can't
// be created there, or "": Dockmesh creates plain node-local volumes
// only, since agents create volumes without driver options.
func missingVolumeProblem(ctx context.Context, v RestoreVolumePlan, members []clusterMember, inspect inspectFn) string {
	if v.Class == ClassShared {
		return fmt.Sprintf("network volume %s does not exist on node %s; pick a node that has it, or start a task there once", v.Dest, v.NodeName)
	}
	for _, m := range members {
		if m.HostID == v.hostID {
			continue
		}
		fact, ok, err := inspect(ctx, m.HostID, v.Dest)
		if err != nil || !ok {
			continue
		}
		if (fact.Driver != "" && fact.Driver != "local") || len(fact.Options) > 0 {
			return fmt.Sprintf("volume %s needs driver options and does not exist on node %s; start a task there once, then restore", v.Dest, v.NodeName)
		}
	}
	return ""
}

// pinnedNode returns the node the services' placement constraints pin
// them to (node.hostname == X or node.id == X), or "".
func pinnedNode(users []clusterService, byHostname map[string]string) string {
	for _, svc := range users {
		for _, c := range svc.Constraints {
			key, val, ok := strings.Cut(c, "==")
			if !ok {
				continue
			}
			key, val = strings.TrimSpace(key), strings.TrimSpace(val)
			switch key {
			case "node.hostname":
				if id := byHostname[val]; id != "" {
					return id
				}
			case "node.id":
				return val
			}
		}
	}
	return ""
}

func serviceIDs(svcs []clusterService) []string {
	out := make([]string, 0, len(svcs))
	for _, s := range svcs {
		out = append(out, s.ID)
	}
	return out
}

// taskNodesOf returns the nodes where a task of service id runs or is
// about to run.
func taskNodesOf(tasks []agents.SwarmTask, id string) map[string]bool {
	out := map[string]bool{}
	for _, t := range tasks {
		if t.ServiceID != id || t.NodeID == "" || t.DesiredState != "running" {
			continue
		}
		out[t.NodeID] = true
	}
	return out
}

// ClusterRestorePlan answers which copy of each volume of a cluster run
// goes to which node, with the defaults the restore would take for
// choices left empty. target is the stack to restore into (stack runs).
func (s *Service) ClusterRestorePlan(ctx context.Context, runID int64, target string, choices []ClusterVolumeChoice) (*ClusterRestorePlan, error) {
	run, err := s.store.getRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	if run.ClusterID == "" {
		return nil, fmt.Errorf("%w: not a cluster run", ErrRestoreChoice)
	}
	return s.planRunRestore(ctx, run, target, choices)
}

func (s *Service) planRunRestore(ctx context.Context, run *Run, target string, choices []ClusterVolumeChoice) (*ClusterRestorePlan, error) {
	if len(run.Sources) == 0 {
		return nil, errors.New("run has no sources")
	}
	source := run.Sources[0].Name
	stackRun := run.Sources[0].Type == "stack"
	if target == "" {
		target = source
	}
	copies, err := s.store.runCopies(ctx, run.ID)
	if err != nil {
		return nil, err
	}
	if len(copies) == 0 {
		return nil, fmt.Errorf("%w: the run recorded no volume copies", ErrNotRestorable)
	}
	facts := s.exec.clusterFacts()
	if facts == nil {
		return nil, errClustersUnavailable
	}
	snap, err := facts.Snapshot(ctx, run.ClusterID, "")
	if err != nil {
		return nil, fmt.Errorf("read cluster %s: %w", run.ClusterID, err)
	}
	inspect := func(ctx context.Context, hostID, name string) (volumeFact, bool, error) {
		f, err := facts.Volume(ctx, hostID, name)
		if errors.Is(err, errVolumeAbsent) {
			return volumeFact{}, false, nil
		}
		return f, err == nil, err
	}
	return planClusterRestore(ctx, run.ClusterID, source, target, stackRun, copies, snap, choices, inspect)
}

// restoreCluster restores a cluster run: each volume's picked copy goes
// to its picked node, stack files to the server's stacks root. Volumes
// that running tasks use are refused, never scaled down.
func (s *Service) restoreCluster(ctx context.Context, run *Run, job *Job, kind string, opts RestoreOptions) (*RestoreReport, error) {
	if kind == "volume" && opts.Target != run.Sources[0].Name {
		return nil, fmt.Errorf("%w: a volume of a cluster backup is restored under its own name", ErrRestoreChoice)
	}
	plan, err := s.planRunRestore(ctx, run, opts.Target, opts.Cluster)
	if err != nil {
		return nil, err
	}
	if err := restoreProblems(plan); err != nil {
		return nil, err
	}
	if err := firstInUse(plan); err != nil {
		return nil, err
	}
	facts := s.exec.clusterFacts()
	report := &RestoreReport{Kind: kind, ClusterID: run.ClusterID, Mode: "merge", FilesRestored: []string{}, VolumesRestored: []string{}}
	if opts.Replace {
		report.Mode = "replace"
	}
	if run.Unverified() {
		report.Warnings = append(report.Warnings, "the backup has no recorded checksum; its archive was only checked for being complete and readable")
	}
	var lockStacks, keys []string
	stackName := ""
	if kind == "stack" {
		stackName = opts.Target
		report.StackName = opts.Target
		lockStacks = []string{opts.Target}
		keys = []string{"stack:" + opts.Target}
	}
	dests := map[string]restoreDest{}
	for _, v := range plan.Volumes {
		if v.Skipped != "" {
			report.Warnings = append(report.Warnings, v.Skipped)
			continue
		}
		if v.Placement != "" {
			report.Warnings = append(report.Warnings, v.Placement)
		}
		for _, st := range v.stacks {
			if !slices.Contains(lockStacks, st) {
				lockStacks = append(lockStacks, st)
			}
		}
		h, err := s.exec.resolveHost(v.hostID)
		if err != nil {
			return nil, fmt.Errorf("restore to node %s: %w", v.NodeName, err)
		}
		entry := copyEntry(v.Volume, v.Class, v.CopyNode)
		dests[strings.TrimSuffix(strings.TrimPrefix(entry, "volumes/"), ".tar.gz")] = restoreDest{Name: v.Dest, Host: h, Node: v.NodeName}
		keys = append(keys, "volume:"+v.hostID+"/"+v.Dest)
		if v.Class == ClassShared {
			keys = append(keys, "volume:cluster:"+run.ClusterID+"/"+v.Dest)
		}
		if opts.CheckVolume != nil {
			if err := opts.CheckVolume(ctx, v.hostID, v.Dest); err != nil {
				return nil, err
			}
		}
	}
	if opts.LockStack != nil {
		sort.Strings(lockStacks)
		for _, st := range lockStacks {
			release, err := opts.LockStack(run.ClusterID, st)
			if err != nil {
				return nil, err
			}
			defer release()
		}
	}
	freeSlot, err := s.restoreSlot()
	if err != nil {
		return nil, err
	}
	defer freeSlot()
	release, err := s.claimRestore(keys)
	if err != nil {
		return nil, err
	}
	defer release()

	op := operations.FromContext(ctx)
	readCtx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	op.AllowCancel(stop)
	stored, check, err := s.fetchVerified(readCtx, run, job, kind)
	op.DisallowCancel(readCtx)
	if cause := stopCause(readCtx); cause != nil {
		if stored != nil {
			_ = stored.Close()
		}
		return nil, fmt.Errorf("restore stopped before anything was written: %w", cause)
	}
	if err != nil {
		return nil, err
	}
	defer stored.Close()

	// The tasks may have started again while the archive downloaded.
	op.StepStart(StepRestoreCheck, "")
	picked := make([]ClusterVolumeChoice, 0, len(plan.Volumes))
	for _, v := range plan.Volumes {
		if v.Skipped == "" {
			picked = append(picked, ClusterVolumeChoice{Volume: v.Volume, CopyNode: v.CopyNode, Node: v.Node})
		}
	}
	again, err := s.planRunRestore(ctx, run, opts.Target, picked)
	if err != nil {
		return nil, err
	}
	if err := restoreProblems(again); err != nil {
		return nil, err
	}
	if err := firstInUse(again); err != nil {
		return nil, err
	}
	for _, d := range dests {
		if err := checkVolumeFree(ctx, d.Host, d.Name); err != nil {
			return nil, err
		}
	}
	op.StepDone(StepRestoreCheck, "")
	op.StepStart(StepRestoreWrite, "")
	for _, v := range plan.Volumes {
		if v.Skipped != "" {
			continue
		}
		rc := RestoredCopy{Volume: v.Dest, Node: v.Node, NodeName: v.NodeName}
		if v.Class == ClassLocal {
			rc.From = v.CopyNode
		}
		if !v.Exists {
			labels := map[string]string{}
			if kind == "stack" {
				labels["com.docker.stack.namespace"] = opts.Target
			}
			if err := facts.CreateVolume(ctx, v.hostID, v.Dest, "local", labels); err != nil {
				return report, fmt.Errorf("create volume %s on node %s: %w", v.Dest, v.NodeName, err)
			}
			op.Logf("info", "created volume %s on node %s", v.Dest, v.NodeName)
			rc.Created = true
		}
		report.Copies = append(report.Copies, rc)
	}
	plain, err := s.plaintext(stored, run)
	if err != nil {
		return nil, err
	}
	return report, s.restoreStackInto(ctx, stackName, plain, dests, check.diskNeed, opts.Replace, report)
}
