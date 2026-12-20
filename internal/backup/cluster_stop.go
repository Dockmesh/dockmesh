package backup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/dockmesh/dockmesh/internal/clusters"
	"github.com/dockmesh/dockmesh/internal/i18n"
	"github.com/dockmesh/dockmesh/internal/notices"
	"github.com/dockmesh/dockmesh/internal/rbac"
)

// StackScaler scales services of a stack on a Swarm cluster for the stop
// option, through the same path as a manual scale.
type StackScaler interface {
	// LockStack takes the stack's cluster lock for a backup run.
	LockStack(clusterID, stack string) (release func(), err error)
	// ScaleService sets the replicated service (its full Swarm name) to
	// replicas and records the count as a manual scale does. The caller
	// holds the stack lock; by names the actor in the audit log.
	ScaleService(ctx context.Context, clusterID, stack, service string, replicas uint64, by string) error
}

type stackScalerRef struct{ s StackScaler }

func (e *Executor) stackScaler() StackScaler {
	if ref := e.scaler.Load(); ref != nil {
		return ref.s
	}
	return nil
}

// ErrStopServices fails a run whose services can't be stopped for the
// backup; nothing was archived then.
var ErrStopServices = errors.New("the services can't be stopped for the backup")

// Waits of the stop option: for the lock of the stack, for the tasks to go
// down or come up, and between attempts to scale a service back.
var (
	stopLockWait  = 5 * time.Minute
	stopTaskWait  = 5 * time.Minute
	stopPoll      = 2 * time.Second
	scaleBackWait = 10 * time.Second
)

const scaleBackAttempts = 3

// taskDown are the Swarm task states of a task whose container is gone.
var taskDown = map[string]bool{"shutdown": true, "complete": true, "failed": true, "rejected": true, "orphaned": true, "remove": true}

// scaledService is a service the stop option scaled to 0 and the count it
// goes back to.
type scaledService struct {
	ID       string
	Name     string
	Replicas uint64
}

// stopTargets lists the services the stop option scales to 0: those of the
// job's stack that mount a planned volume and run at least one replica. A
// global or job service can't be scaled to 0 and fails the run.
func stopTargets(plan *ClusterPlan, snap clusterSnapshot) ([]scaledService, error) {
	mounting := map[string]bool{}
	for _, pv := range plan.Volumes {
		for _, name := range pv.Services {
			mounting[name] = true
		}
	}
	var out []scaledService
	for _, svc := range snap.Services {
		if !mounting[svc.Name] || svc.Stack != plan.Stack {
			continue
		}
		if svc.Mode != "replicated" {
			return nil, fmt.Errorf("%w: service %s runs in %s mode and can't be stopped for the backup; use a dump hook instead", ErrStopServices, svc.Name, svc.Mode)
		}
		if svc.Replicas == nil || *svc.Replicas == 0 {
			continue
		}
		out = append(out, scaledService{ID: svc.ID, Name: svc.Name, Replicas: *svc.Replicas})
	}
	slices.SortFunc(out, func(a, b scaledService) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// CheckStopServices refuses the stop option on a job whose stack has a
// global or job service mounting a backed-up volume.
func (s *Service) CheckStopServices(ctx context.Context, in JobInput) error {
	if !in.StopServices {
		return nil
	}
	plan, snap, err := s.exec.planJob(ctx, &Job{ClusterID: in.ClusterID, Sources: in.Sources, SharedVolumes: in.SharedVolumes})
	if err != nil {
		return err
	}
	_, err = stopTargets(plan, snap)
	return err
}

// lockStack takes the stack's cluster lock, waiting while another
// operation holds it.
func (e *Executor) lockStack(ctx context.Context, runID int64, sc StackScaler, clusterID, stack string) (func(), error) {
	deadline := time.Now().Add(stopLockWait)
	logged := false
	for {
		release, err := sc.LockStack(clusterID, stack)
		if err == nil {
			return release, nil
		}
		if time.Now().After(deadline) {
			return nil, err
		}
		if !logged {
			e.logf(ctx, runID, "info", "waiting for the stack: %s", err)
			logged = true
		}
		select {
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		case <-e.after(stopPoll):
		}
	}
}

// stopServices scales the targets to 0 and waits until their tasks are
// gone. Each count is recorded before its service is scaled, so a crash
// in between leaves a row the repair pass finds. The returned list holds
// every recorded service, also when an error follows: the caller scales
// them back.
func (e *Executor) stopServices(ctx context.Context, runID int64, job *Job, plan *ClusterPlan, targets []scaledService) ([]scaledService, error) {
	sc := e.stackScaler()
	var done []scaledService
	for _, t := range targets {
		if err := e.store.recordScaled(ctx, runID, plan.ClusterID, plan.Stack, t, t.Replicas); err != nil {
			return done, fmt.Errorf("record the count of service %s: %w", t.Name, err)
		}
		done = append(done, t)
		e.logf(ctx, runID, "info", "scaling service %s from %d to 0 for the backup", t.Name, t.Replicas)
		if err := sc.ScaleService(ctx, plan.ClusterID, plan.Stack, t.Name, 0, scaleActor(job, runID)); err != nil {
			return done, fmt.Errorf("%w: scale service %s to 0: %w", ErrStopServices, t.Name, err)
		}
	}
	ids := make([]string, len(done))
	for i, t := range done {
		ids[i] = t.ID
	}
	err := e.waitTasks(ctx, plan, func(snap clusterSnapshot) (bool, string) {
		var up []string
		for _, t := range snap.Tasks {
			if slices.Contains(ids, t.ServiceID) && !taskDown[t.State] {
				up = append(up, t.ID)
			}
		}
		return len(up) == 0, fmt.Sprintf("%d task(s) still running", len(up))
	})
	if err != nil {
		return done, fmt.Errorf("%w: the tasks did not stop: %w", ErrStopServices, err)
	}
	e.logf(ctx, runID, "info", "%d service(s) stopped", len(done))
	return done, nil
}

// waitTasks polls the cluster until ready reports true or stopTaskWait
// passes; the last note says what was still missing.
func (e *Executor) waitTasks(ctx context.Context, plan *ClusterPlan, ready func(clusterSnapshot) (bool, string)) error {
	deadline := time.Now().Add(stopTaskWait)
	note := ""
	for {
		snap, err := e.clusterFacts().Snapshot(ctx, plan.ClusterID, plan.Stack)
		if err == nil {
			var ok bool
			if ok, note = ready(snap); ok {
				return nil
			}
		} else {
			note = err.Error()
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("gave up after %s: %s", stopTaskWait, note)
		}
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-e.after(stopPoll):
		}
	}
}

// scaleBack returns every stopped service to its recorded count. It runs
// on a context that survives cancellation of the run. A service that
// can't be scaled back after scaleBackAttempts is left to the repair pass
// and raises a notice; the error lists those services.
func (e *Executor) scaleBack(ctx context.Context, runID int64, job *Job, plan *ClusterPlan, stopped []scaledService) error {
	ctx = context.WithoutCancel(ctx)
	sc := e.stackScaler()
	var failed []string
	var back []scaledService
	for _, t := range stopped {
		var err error
		for attempt := 1; attempt <= scaleBackAttempts; attempt++ {
			if err = sc.ScaleService(ctx, plan.ClusterID, plan.Stack, t.Name, t.Replicas, scaleActor(job, runID)); err == nil {
				break
			}
			e.logf(ctx, runID, "warn", "scale service %s back to %d (attempt %d of %d): %s", t.Name, t.Replicas, attempt, scaleBackAttempts, err)
			if attempt < scaleBackAttempts {
				<-e.after(scaleBackWait)
			}
		}
		if err != nil {
			if perr := e.store.setScalePending(ctx, runID, t.Name); perr != nil {
				slog.Warn("backup scale-back pending", "run", runID, "service", t.Name, "err", perr)
			}
			e.raiseScaledDown(ctx, plan.ClusterID, plan.Stack, t.Name, job.Name, t.Replicas, err)
			failed = append(failed, fmt.Sprintf("service %s is still at 0 (should be %d): %s", t.Name, t.Replicas, err))
			continue
		}
		if err := e.store.setScaleRestored(ctx, runID, t.Name); err != nil {
			slog.Warn("backup scale-back restored", "run", runID, "service", t.Name, "err", err)
		}
		e.logf(ctx, runID, "info", "scaled service %s back to %d", t.Name, t.Replicas)
		back = append(back, t)
	}
	if len(back) > 0 {
		err := e.waitTasks(ctx, plan, func(snap clusterSnapshot) (bool, string) {
			var short []string
			for _, t := range back {
				n := uint64(0)
				for _, task := range snap.Tasks {
					if task.ServiceID == t.ID && task.State == "running" && task.DesiredState == "running" {
						n++
					}
				}
				if n < t.Replicas {
					short = append(short, fmt.Sprintf("%s %d of %d", t.Name, n, t.Replicas))
				}
			}
			return len(short) == 0, "running: " + strings.Join(short, ", ")
		})
		if err != nil {
			e.logf(ctx, runID, "warn", "the services were scaled back but not all tasks run yet: %s", err)
		}
	}
	if len(failed) > 0 {
		return errors.New(strings.Join(failed, "; "))
	}
	return nil
}

func scaleActor(job *Job, runID int64) string {
	return fmt.Sprintf("backup job %s, run %d", job.Name, runID)
}

func scaledDownNoticeKey(clusterID, service string) string {
	return "backups.scaled-down." + clusterID + "." + service
}

func (e *Executor) raiseScaledDown(ctx context.Context, clusterID, stack, service, jobName string, replicas uint64, cause error) {
	if e.notices == nil {
		return
	}
	short := strings.TrimPrefix(service, stack+"_")
	if err := e.notices.Raise(ctx, notices.RaiseInput{
		Key:      scaledDownNoticeKey(clusterID, service),
		Audience: notices.WithPermission(string(rbac.PermBackupsUpdate)),
		Severity: notices.SevCritical,
		Title:    i18n.Msg("notice.backup_scaled_down.title", service),
		Body:     i18n.Msg("notice.backup_scaled_down.body", service, jobName, replicas, cause.Error()),
		Link:     "/stacks/" + url.PathEscape(stack) + "?scale=" + url.QueryEscape(short),
	}); err != nil {
		slog.Warn("backup scaled-down notice", "service", service, "err", err)
	}
}

func (e *Executor) resolveScaledDown(ctx context.Context, clusterID, service string) {
	if e.notices == nil {
		return
	}
	if err := e.notices.Resolve(ctx, scaledDownNoticeKey(clusterID, service)); err != nil {
		slog.Warn("backup scaled-down notice", "service", service, "err", err)
	}
}

// pendingScale is a service a run left at 0 whose scale-back the repair
// pass still owes.
type pendingScale struct {
	RunID     int64
	ClusterID string
	Stack     string
	Service   string
	ServiceID string
	Replicas  uint64
	JobName   string
}

// RepairScaledDown scales back the services that an interrupted run, or a
// run whose own scale-back failed, left at 0. A service whose count is no
// longer 0 was scaled by someone else, and a service or cluster that was
// removed or recreated since is not the one the run stopped: both are left
// as they are. Rows that
// can't be repaired yet (cluster or agents not reachable, stack busy) stay
// for the next pass. It reports how many rows it settled.
func (s *Service) RepairScaledDown(ctx context.Context) int {
	e := s.exec
	sc, facts := e.stackScaler(), e.clusterFacts()
	if sc == nil || facts == nil {
		return 0
	}
	rows, err := e.store.pendingScaled(ctx)
	if err != nil {
		slog.Warn("backup scale repair", "err", err)
		return 0
	}
	settled := 0
	for _, p := range rows {
		if err := e.repairScale(ctx, sc, facts, p); err != nil {
			slog.Debug("backup scale repair", "service", p.Service, "err", err)
			e.raiseScaledDown(ctx, p.ClusterID, p.Stack, p.Service, p.JobName, p.Replicas, err)
			continue
		}
		settled++
	}
	return settled
}

func (e *Executor) repairScale(ctx context.Context, sc StackScaler, facts clusterFacts, p pendingScale) error {
	release, err := sc.LockStack(p.ClusterID, p.Stack)
	if err != nil {
		return err
	}
	defer release()
	snap, err := facts.Snapshot(ctx, p.ClusterID, p.Stack)
	if err != nil && !errors.Is(err, clusters.ErrNotFound) {
		return err
	}
	i := slices.IndexFunc(snap.Services, func(c clusterService) bool { return c.Name == p.Service })
	switch {
	case err != nil:
		slog.Info("backup scale repair: cluster is gone", "cluster", p.ClusterID, "run", p.RunID)
	case i < 0 || p.ServiceID != "" && snap.Services[i].ID != p.ServiceID:
		slog.Info("backup scale repair: service is gone or was recreated", "service", p.Service, "run", p.RunID)
	case snap.Services[i].Replicas == nil || *snap.Services[i].Replicas != 0:
		slog.Info("backup scale repair: service was scaled meanwhile, left as it is", "service", p.Service, "run", p.RunID)
	default:
		if err := sc.ScaleService(ctx, p.ClusterID, p.Stack, p.Service, p.Replicas, fmt.Sprintf("backup job %s, repair of run %d", p.JobName, p.RunID)); err != nil {
			return err
		}
		slog.Info("backup scale repair: service scaled back", "service", p.Service, "replicas", p.Replicas, "run", p.RunID)
		e.logf(ctx, p.RunID, "info", "repair: scaled service %s back to %d", p.Service, p.Replicas)
	}
	if err := e.store.setScaleRestored(ctx, p.RunID, p.Service); err != nil {
		return err
	}
	e.resolveScaledDown(ctx, p.ClusterID, p.Service)
	return nil
}

// RunScaleRepair repeats RepairScaledDown until ctx ends. The first pass
// runs at once; agents that connect after a restart are picked up by the
// next ones.
func (s *Service) RunScaleRepair(ctx context.Context, every time.Duration) {
	for {
		s.RepairScaledDown(ctx)
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
	}
}

// -----------------------------------------------------------------------------
// store
// -----------------------------------------------------------------------------

func (s *store) recordScaled(ctx context.Context, runID int64, clusterID, stack string, svc scaledService, replicas uint64) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO backup_run_scaled (run_id, cluster_id, stack, service, service_id, replicas) VALUES (?, ?, ?, ?, ?, ?)`,
		runID, clusterID, stack, svc.Name, svc.ID, int64(min(replicas, 1<<31))) //nolint:gosec // bounded
	return err
}

func (s *store) setScaleRestored(ctx context.Context, runID int64, service string) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE backup_run_scaled SET restored_at = CURRENT_TIMESTAMP, pending = 0
		WHERE run_id = ? AND service = ? AND restored_at IS NULL`, runID, service)
	return err
}

func (s *store) setScalePending(ctx context.Context, runID int64, service string) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE backup_run_scaled SET pending = 1 WHERE run_id = ? AND service = ? AND restored_at IS NULL`, runID, service)
	return err
}

// pendingScaled lists the scale-backs the repair pass owes, oldest first.
func (s *store) pendingScaled(ctx context.Context) ([]pendingScale, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT sc.run_id, sc.cluster_id, sc.stack, sc.service, sc.service_id, sc.replicas, COALESCE(r.job_name, '')
		FROM backup_run_scaled sc LEFT JOIN backup_runs r ON r.id = sc.run_id
		WHERE sc.pending = 1 AND sc.restored_at IS NULL
		ORDER BY sc.run_id, sc.service`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []pendingScale
	for rows.Next() {
		var p pendingScale
		var n int64
		if err := rows.Scan(&p.RunID, &p.ClusterID, &p.Stack, &p.Service, &p.ServiceID, &n, &p.JobName); err != nil {
			return nil, err
		}
		p.Replicas = uint64(max(n, 0))
		out = append(out, p)
	}
	return out, rows.Err()
}

// claimInterruptedScaled hands the scale-backs of runs still marked
// running to the repair pass. It runs in the same transaction that fails
// those runs, so a second start finds nothing left to claim.
func claimInterruptedScaled(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `
		UPDATE backup_run_scaled SET pending = 1
		WHERE restored_at IS NULL AND run_id IN (SELECT id FROM backup_runs WHERE status = ?)`, StatusRunning)
	return err
}
