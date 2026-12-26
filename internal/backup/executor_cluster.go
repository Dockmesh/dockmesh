package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"strings"

	"github.com/dockmesh/dockmesh/internal/i18n"
	"github.com/dockmesh/dockmesh/internal/notices"
	"github.com/dockmesh/dockmesh/internal/operations"
	"github.com/dockmesh/dockmesh/internal/rbac"
)

// errClustersUnavailable is returned for cluster jobs on a server without
// Swarm support.
var errClustersUnavailable = errors.New("clusters are not available")

// clusterSpecs returns the volumes a cluster job's source covers and the
// stack whose services mount them ("" for a volume job: any service).
func (e *Executor) clusterSpecs(ctx context.Context, job *Job) ([]volumeSpec, string, error) {
	if len(job.Sources) != 1 {
		return nil, "", fmt.Errorf("expected exactly one source, got %d", len(job.Sources))
	}
	src := job.Sources[0]
	switch src.Type {
	case "stack":
		dir, err := e.stacks.Dir(src.Name)
		if err != nil {
			return nil, "", fmt.Errorf("stack dir: %w", err)
		}
		env, err := e.stackEnv(ctx, dir, src.Name)
		if err != nil {
			return nil, "", err
		}
		specs, err := stackVolumeSpecs(ctx, dir, src.Name, env)
		return specs, src.Name, err
	case "volume":
		return []volumeSpec{{Name: src.Name}}, "", nil
	default:
		return nil, "", fmt.Errorf("%w on a cluster: %s", ErrUnknownSourceType, src.Type)
	}
}

type clusterFactsRef struct{ facts clusterFacts }

func (e *Executor) clusterFacts() clusterFacts {
	if ref := e.cluster.Load(); ref != nil {
		return ref.facts
	}
	return nil
}

// planJob resolves where the volumes of a cluster job live right now.
func (e *Executor) planJob(ctx context.Context, job *Job) (*ClusterPlan, clusterSnapshot, error) {
	facts := e.clusterFacts()
	if facts == nil {
		return nil, clusterSnapshot{}, errClustersUnavailable
	}
	specs, stack, err := e.clusterSpecs(ctx, job)
	if err != nil {
		return nil, clusterSnapshot{}, err
	}
	return planCluster(ctx, facts, job.ClusterID, stack, specs, job.SharedVolumes, stack == "")
}

// clusterRun is a planned cluster run: the plan, the Swarm state it was
// made from, the job with its hooks placed in tasks and the host that
// runs them. skipped lists the hooks left out, as warnings.
type clusterRun struct {
	plan    *ClusterPlan
	snap    clusterSnapshot
	hookJob *Job
	host    clusterHookHost
	skipped []string
}

// prepareCluster plans a cluster run, places its hooks in the tasks they
// run in and records its copies before the first byte is read. A blocker
// or a hook without a task fails the run here, before anything runs or is
// written. Skipped hooks go into the plan's warnings, so the manifest
// holds them.
func (e *Executor) prepareCluster(ctx context.Context, job *Job, runID int64) (*clusterRun, error) {
	plan, snap, err := e.planJob(ctx, job)
	if err != nil {
		return nil, err
	}
	e.syncAgentNotices(ctx, job, plan, snap)
	for _, w := range plan.Warnings {
		e.logf(ctx, runID, "warn", "%s", w)
	}
	if len(plan.Blockers) > 0 {
		return nil, blockerError(plan)
	}
	cr := &clusterRun{plan: plan, snap: snap}
	if cr.hookJob, cr.host, cr.skipped, err = e.placeHooks(ctx, runID, job, plan, snap); err != nil {
		return nil, err
	}
	plan.Warnings = append(plan.Warnings, cr.skipped...)
	for _, pv := range plan.Volumes {
		for _, c := range pv.Copies {
			e.logf(ctx, runID, "info", "volume %s (%s): copy on node %s", pv.Name, pv.Class, c.NodeName)
		}
	}
	if err := e.store.setRunCopies(ctx, runID, planCopies(plan)); err != nil {
		return nil, fmt.Errorf("record the run's copies: %w", err)
	}
	return cr, nil
}

// placeHooks returns job with its hooks placed in the tasks of snap, the
// host that runs them and the hooks it skipped.
func (e *Executor) placeHooks(ctx context.Context, runID int64, job *Job, plan *ClusterPlan, snap clusterSnapshot) (*Job, clusterHookHost, []string, error) {
	hookJob := *job
	host := clusterHookHost{hosts: map[string]hostBackupTarget{}, hostIDs: map[string]string{}}
	var skipped []string
	for _, list := range []*[]Hook{&hookJob.PreHooks, &hookJob.PostHooks} {
		placed, skip, err := clusterHooks(*list, plan, snap)
		if err != nil {
			return nil, clusterHookHost{}, nil, err
		}
		for _, s := range skip {
			e.logf(ctx, runID, "warn", "%s", s)
		}
		skipped = append(skipped, skip...)
		*list = nil
		for _, t := range placed {
			h, err := e.resolveHost(t.HostID)
			if err != nil {
				return nil, clusterHookHost{}, nil, fmt.Errorf("%w: node %s: %w", ErrHookTask, t.Node, err)
			}
			host.hosts[t.Hook.Container] = stoppableHost{h}
			host.hostIDs[t.Hook.Container] = t.HostID
			e.logf(ctx, runID, "info", "hook of service %s runs in its task on node %s", t.Hook.Service, t.Node)
			*list = append(*list, t.Hook)
		}
	}
	return &hookJob, host, skipped, nil
}

// replacePostHooks places the post-hooks again after the stop option
// scaled the services back: the tasks they were placed in are gone.
func (e *Executor) replacePostHooks(ctx context.Context, runID int64, job *Job, plan *ClusterPlan) ([]Hook, clusterHookHost, []string, error) {
	snap, err := e.clusterFacts().Snapshot(ctx, plan.ClusterID, plan.Stack)
	if err != nil {
		return nil, clusterHookHost{}, nil, fmt.Errorf("read cluster %s: %w", plan.ClusterID, err)
	}
	postOnly := *job
	postOnly.PreHooks = nil
	placed, host, skipped, err := e.placeHooks(ctx, runID, &postOnly, plan, snap)
	if err != nil {
		return nil, clusterHookHost{}, nil, err
	}
	return placed.PostHooks, host, skipped, nil
}

// streamCluster writes the format-2 archive of a planned cluster run.
func (e *Executor) streamCluster(ctx context.Context, runID int64, job *Job, plan *ClusterPlan, w io.Writer) (int64, error) {
	dir := ""
	if job.Sources[0].Type == "stack" {
		d, err := e.stacks.Dir(job.Sources[0].Name)
		if err != nil {
			return 0, fmt.Errorf("stack dir: %w", err)
		}
		dir = d
	}
	pick := func(hostID string) (volumeTarSource, error) {
		h, err := e.resolveHost(hostID)
		if err != nil {
			return nil, err
		}
		return stoppableHost{h}, nil
	}
	done := func(entry string, n int64, sum string) {
		e.logf(ctx, runID, "info", "archived %s (%s)", entry, operations.HumanBytes(n))
		if err := e.store.setCopyResult(context.WithoutCancel(ctx), runID, entry, n, sum); err != nil {
			slog.Warn("backup record copy", "run", runID, "entry", entry, "err", err)
		}
	}
	return tarCluster(ctx, plan, pick, stackFiles(e.docker), dir, done, w)
}

// recheckCluster compares where the tasks run after the archive was
// written with the plan. A task that moved to a node without an archived
// copy leaves data the archive doesn't hold; the run warns about it.
func (e *Executor) recheckCluster(ctx context.Context, runID int64, plan *ClusterPlan) error {
	after, err := e.clusterFacts().Snapshot(ctx, plan.ClusterID, plan.Stack)
	if err != nil {
		e.logf(ctx, runID, "warn", "could not check whether tasks moved during the backup: %s", err)
		return nil
	}
	moved := movedTasks(plan, after)
	if len(moved) == 0 {
		return nil
	}
	for _, m := range moved {
		e.logf(ctx, runID, "warn", "%s", m)
	}
	return errors.New(strings.Join(moved, " "))
}

func nodeAgentNoticeKey(clusterID, nodeID string) string {
	return "backups.node-without-agent." + clusterID + "." + nodeID
}

// syncAgentNotices raises a notice for every node that holds data of the
// job's volumes but has no agent, and resolves the notice of every node
// of the cluster that has an agent now or left the Swarm.
func (e *Executor) syncAgentNotices(ctx context.Context, job *Job, plan *ClusterPlan, snap clusterSnapshot) {
	if e.notices == nil {
		return
	}
	ctx = context.WithoutCancel(ctx)
	byNode := map[string][]string{}
	names := map[string]string{}
	for _, b := range plan.Blockers {
		if b.Code == BlockNodeWithoutAgent {
			byNode[b.NodeID] = append(byNode[b.NodeID], b.Volume)
			names[b.NodeID] = b.NodeName
		}
	}
	aud := notices.WithPermission(string(rbac.PermBackupsUpdate))
	for nodeID := range byNode {
		if err := e.notices.Raise(ctx, notices.RaiseInput{
			Key: nodeAgentNoticeKey(job.ClusterID, nodeID), Audience: aud, Severity: notices.SevWarning,
			Title: i18n.Msg("notice.backup_node_agent.title", names[nodeID]),
			Body:  i18n.Msg("notice.backup_node_agent.body", names[nodeID]),
			Link:  "/hosts?add=1&name=" + url.QueryEscape(names[nodeID]),
		}); err != nil {
			slog.Warn("backup node agent notice", "node", nodeID, "err", err)
		}
	}
	withAgent := map[string]bool{}
	for _, m := range snap.Members {
		withAgent[m.NodeID] = true
	}
	inSwarm := map[string]bool{}
	for _, n := range snap.Nodes {
		inSwarm[n.ID] = true
	}
	open, err := e.notices.Open(ctx)
	if err != nil {
		slog.Warn("backup node agent notices", "err", err)
		return
	}
	prefix := nodeAgentNoticeKey(job.ClusterID, "")
	for _, n := range open {
		nodeID, ok := strings.CutPrefix(n.Key, prefix)
		if !ok || len(byNode[nodeID]) > 0 || (!withAgent[nodeID] && inSwarm[nodeID]) {
			continue
		}
		if err := e.notices.Resolve(ctx, n.Key); err != nil {
			slog.Warn("backup node agent notice", "node", nodeID, "err", err)
		}
	}
}
