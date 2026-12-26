package backup

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dockmesh/dockmesh/internal/backup/targets"
	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/deploy"
	"github.com/dockmesh/dockmesh/internal/docker"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/labtime"
	"github.com/dockmesh/dockmesh/internal/notices"
	"github.com/dockmesh/dockmesh/internal/notifications"
	"github.com/dockmesh/dockmesh/internal/operations"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/secrets"
	"github.com/dockmesh/dockmesh/internal/stackhelper"
	"github.com/dockmesh/dockmesh/internal/stacks"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

// Executor turns a Job into a Run: pre-hooks → tar → encrypt → upload →
// post-hooks → retention. One method per phase keeps the orchestration
// readable.
type Executor struct {
	store   *store
	db      *sql.DB
	docker  *docker.Client
	hosts   hostResolver
	stacks  *stacks.Manager
	secrets *secrets.Service
	paths   SystemPaths
	notifs  *notifications.Service
	notices *notices.Service
	ops     *operations.Service
	globals deploy.GlobalVars
	// cluster reads where the volumes of cluster jobs live; empty without
	// Swarm support. Set after the scheduler may already run.
	cluster atomic.Pointer[clusterFactsRef]
	scaler  atomic.Pointer[stackScalerRef]

	// runOps carries the operation of a run from begin to complete.
	runOps sync.Map
	// after is time.After; tests replace it to wait without sleeping.
	after func(time.Duration) <-chan time.Time
	// isAdmin reports whether a user is an admin now, nil until wired.
	isAdmin atomic.Pointer[func(userID string) bool]
	// waiting holds the ids of jobs whose run waits for its agent.
	waiting sync.Map
	// failedTargets holds the saved targets retention leaves alone for a
	// while.
	failedTargets failedTargets
}

// A scheduled run of an agent host that is not connected waits this long
// for it, checking every agentPoll: a run that fires while agents
// reconnect after a server restart would otherwise skip a whole day.
const (
	agentWait = 5 * time.Minute
	agentPoll = 5 * time.Second
)

type waitForHostKey struct{}

// withHostWait marks ctx as a scheduled run that waits for its host.
func withHostWait(ctx context.Context) context.Context {
	return context.WithValue(ctx, waitForHostKey{}, true)
}

// Steps of a backup run, in order, as reported to its operation.
const (
	StepPrepare   = "prepare"
	StepPreHooks  = "pre_hooks"
	StepArchive   = "archive"
	StepVerify    = "verify"
	StepPostHooks = "post_hooks"
	StepRetention = "retention"
)

var runSteps = []operations.StepSpec{
	{Key: StepPrepare, Label: "Connect to host and target"},
	{Key: StepPreHooks, Label: "Run pre-backup hooks"},
	{Key: StepArchive, Label: "Archive and upload"},
	{Key: StepVerify, Label: "Read back and verify"},
	{Key: StepPostHooks, Label: "Run post-backup hooks"},
	{Key: StepRetention, Label: "Apply retention"},
}

// hostResolver lets the executor route to local vs remote hosts without
// importing internal/host (that would create a cycle — host imports
// internal/compose which we also need).
type hostResolver interface {
	Pick(id string) (hostBackupTarget, error)
}

// hostBackupTarget is the subset of host.Host the executor needs.
type hostBackupTarget interface {
	VolumeTar(ctx context.Context, name string) (io.ReadCloser, error)
	ContainerExec(ctx context.Context, containerID string, cmd []string) ([]byte, int, error)
	// VolumeImport extracts a tar.gz archive into the volume; replace
	// swaps the volume's contents for the archive's once it extracted
	// completely, needing needBytes of free space.
	VolumeImport(ctx context.Context, name string, src io.Reader, replace bool, needBytes int64) error
	// VolumeInUse names the running containers that mount the volume.
	VolumeInUse(ctx context.Context, name string) ([]string, error)
}

func newExecutor(s *store, db *sql.DB, dc *docker.Client, hosts hostResolver, sm *stacks.Manager, sec *secrets.Service, paths SystemPaths) *Executor {
	return &Executor{store: s, db: db, docker: dc, hosts: hosts, stacks: sm, secrets: sec, paths: paths, after: time.After}
}

// logf appends one captured line to the run-log. Best-effort: if the
// DB insert fails we drop the line into slog instead of failing the
// backup. The store is small + write-mostly so failures are rare.
func (e *Executor) logf(ctx context.Context, runID int64, stream, format string, args ...any) {
	line := format
	if len(args) > 0 {
		line = fmt.Sprintf(format, args...)
	}
	// Lines about a cancelled or stalled run are written after its
	// context ended.
	if err := e.store.appendRunLog(context.WithoutCancel(ctx), runID, stream, line); err != nil {
		slog.Debug("backup runlog append failed", "run", runID, "err", err)
	}
	level := stream
	switch stream {
	case "hook_stdout":
		level = "info"
	case "hook_stderr":
		level = "warn"
	}
	operations.FromContext(ctx).Logf(level, "%s", line)
}

// Run executes one backup job, persisting a backup_runs row throughout.
// Returns the final run record.
func (e *Executor) Run(ctx context.Context, job *Job) (*Run, error) {
	runID, err := e.begin(ctx, job)
	if err != nil {
		return nil, err
	}
	return e.complete(ctx, job, runID)
}

// begin records a new run in state running.
func (e *Executor) begin(ctx context.Context, job *Job) (int64, error) {
	runID, err := e.store.startRun(ctx, job)
	if err != nil {
		return 0, err
	}
	op := e.startOp(ctx, job, runID)
	e.runOps.Store(runID, op)
	ctx = operations.WithOp(ctx, op)
	where := "host=" + defaultStr(job.HostID, "local")
	if job.ClusterID != "" {
		where = "cluster=" + job.ClusterID
	}
	e.logf(ctx, runID, "info", "start: job=%s %s sources=%d target=%s encrypt=%v",
		job.Name, where, len(job.Sources), job.TargetType, job.Encrypt)
	return runID, nil
}

// complete executes a run started with begin and records its outcome.
func (e *Executor) complete(ctx context.Context, job *Job, runID int64) (*Run, error) {
	var op *operations.Op
	if v, ok := e.runOps.LoadAndDelete(runID); ok {
		op = v.(*operations.Op)
	}
	ctx = operations.WithOp(ctx, op)
	runCtx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	op.AllowCancel(stop)
	out, target, loc := e.execute(runCtx, job, runID, stop)
	op.DisallowCancel(runCtx)
	// The outcome is recorded even when the caller went away mid-run.
	ctx = context.WithoutCancel(ctx)
	if err := e.store.finishRun(ctx, runID, out.status, out.size, out.path, out.sum, loc, out.err); err != nil {
		slog.Warn("backup finish run", "run", runID, "err", err)
	}
	if target != nil {
		op.StepStart(StepRetention, "")
		rctx, cancel := context.WithTimeout(ctx, cleanupTimeout)
		e.applyRetention(rctx, runID, job, target, loc)
		cancel()
		op.StepDone(StepRetention, "")
	}

	now := time.Now()
	_ = e.store.updateJobRunTimes(ctx, job.ID, &now, nil)
	e.notifyRun(ctx, job, runID, out)
	if out.status == StatusFailed {
		op.Finish(out.err)
	} else {
		op.Finish(nil)
	}
	return e.store.getRun(ctx, runID)
}

// runOutcome is what execute hands back for the backup_runs row. err is
// the failure, or the warning of a success_with_warnings run.
type runOutcome struct {
	status string
	size   int64
	path   string
	sum    string
	err    error
}

// execute runs the phases of one backup. The target and its location come
// back only when the run produced an archive, so retention never runs
// after a failure.
// ctx ends when a user cancels the run or the transfer stalls; the
// post-hooks run either way.
func (e *Executor) execute(ctx context.Context, job *Job, runID int64, stop context.CancelCauseFunc) (out runOutcome, kept targets.Target, keptLoc *RunLocation) {
	op := operations.FromContext(ctx)
	step := StepPrepare
	fail := func(stage string, err error) runOutcome {
		if cause := stopCause(ctx); cause != nil {
			err = cause
		} else if isTimeout(err) {
			err = fmt.Errorf("%w: %w", ErrTargetStalled, err)
		}
		e.logf(ctx, runID, "error", "%s: %s", stage, err)
		err = fmt.Errorf("%s: %w", stage, err)
		op.StepFail(step, err)
		return runOutcome{status: StatusFailed, err: err}
	}

	op.StepStart(StepPrepare, "")
	var hostTarget hostBackupTarget
	var plan *ClusterPlan
	var warns []string
	var toStop []scaledService
	hookJob := job
	if job.ClusterID != "" {
		// Taken before the plan, so the counts the run records and
		// restores are the ones no deploy or scale changes until the
		// services are back.
		if job.StopServices {
			sc := e.stackScaler()
			if sc == nil || len(job.Sources) != 1 {
				return fail("stop services", errors.New("scaling Swarm services is not available")), nil, nil
			}
			release, err := e.lockStack(ctx, runID, sc, job.ClusterID, job.Sources[0].Name)
			if err != nil {
				return fail("lock stack", err), nil, nil
			}
			defer release()
		}
		cr, err := e.prepareCluster(ctx, job, runID)
		if err != nil {
			return fail("plan", err), nil, nil
		}
		plan, hookJob, hostTarget, warns = cr.plan, cr.hookJob, cr.host, cr.skipped
		if job.StopServices {
			if toStop, err = stopTargets(plan, cr.snap); err != nil {
				return fail("stop services", err), nil, nil
			}
		}
	} else {
		resolved, err := e.resolveHost(job.HostID)
		if errors.Is(err, host.ErrAgentOffline) && ctx.Value(waitForHostKey{}) != nil {
			e.waiting.Store(job.ID, true)
			resolved, err = e.waitForHost(ctx, runID, job.HostID)
			e.waiting.Delete(job.ID)
			if err == nil {
				err = e.reloadJob(ctx, job)
			}
		}
		if err != nil {
			return fail("resolve host", err), nil, nil
		}
		hostTarget = stoppableHost{resolved}
	}
	guard := e.newOwnVolumeGuard(job, runID)
	if err := guard.check(ctx, plan); err != nil {
		return fail("check volumes", err), nil, nil
	}
	if job.Encrypt && !canEncrypt(e.secrets) {
		e.logf(ctx, runID, "error", "%s", ErrEncryptUnavailable)
		op.StepFail(step, ErrEncryptUnavailable)
		return runOutcome{status: StatusFailed, err: ErrEncryptUnavailable}, nil, nil
	}
	target, loc, err := jobTargetAt(ctx, e.store, e.notices, job)
	if err != nil {
		return fail("build target", err), nil, nil
	}
	if err := guard.recheck(ctx); err != nil {
		return fail("check volumes", err), nil, nil
	}
	op.StepDone(StepPrepare, "")

	// Pre-hooks typically stop or lock a service, so once one of them has
	// run, the post-hooks run too, whatever happens afterwards.
	step = StepPreHooks
	if len(hookJob.PreHooks) == 0 {
		op.StepSkip(StepPreHooks, "none configured")
	} else {
		op.StepStart(StepPreHooks, "")
	}
	preRan, preErr := e.runHooks(ctx, runID, "pre", hostTarget, hookJob.PreHooks, guard)
	if preErr == nil || preRan > 0 {
		defer func() { out = e.runPostHooks(ctx, runID, hostTarget, hookJob, guard, out) }()
	}
	if preErr != nil {
		return fail("pre-hooks", preErr), nil, nil
	}
	if len(hookJob.PreHooks) > 0 {
		op.StepDone(StepPreHooks, fmt.Sprintf("%d ran", preRan))
	}
	step = StepArchive
	op.StepStart(StepArchive, "")

	// The services come back as soon as their data is read, before the
	// upload is verified; the deferred call covers every early return.
	// It runs before the post-hooks, which are placed again in the new
	// tasks.
	var stopped []scaledService
	scaledBack := false
	scaleBackNow := func() {
		if scaledBack || len(stopped) == 0 {
			return
		}
		scaledBack = true
		if err := e.scaleBack(ctx, runID, job, plan, stopped); err != nil {
			warns = append(warns, err.Error())
		}
		if len(job.PostHooks) == 0 {
			return
		}
		post, host, skipped, err := e.replacePostHooks(context.WithoutCancel(ctx), runID, job, plan)
		warns = append(warns, skipped...)
		placed := *hookJob
		placed.PostHooks = post
		hookJob = &placed
		if err != nil {
			e.logf(ctx, runID, "warn", "post-hooks not run: %s", err)
			warns = append(warns, "post-hooks not run: "+err.Error())
			return
		}
		hostTarget = host
	}
	defer func() {
		scaleBackNow()
		out = withWarnings(out, warns)
	}()
	if len(toStop) > 0 {
		var err error
		stopped, err = e.stopServices(ctx, runID, job, plan, toStop)
		if err != nil {
			return fail("stop services", err), nil, nil
		}
	}

	act := newActivity()
	defer watchIdle(act, stop)()
	relPath := relativePath(job, runID)
	// Recorded up front so the partial file of a crashed run stays
	// traceable.
	if err := e.store.setRunPath(ctx, runID, relPath, loc); err != nil {
		slog.Warn("backup record run path", "run", runID, "err", err)
	}
	w, err := target.Open(ctx, relPath)
	if err != nil {
		return fail(fmt.Sprintf("open target %q", relPath), err), nil, nil
	}
	// The hash covers the bytes as stored on the target (ciphertext for
	// encrypted runs), which read-back, verify and restore check against.
	hasher := sha256.New()
	stored := &countingWriter{w: w, h: hasher, act: act}
	// Unblocks a write to a target that stopped answering.
	stopAbort := closeOnDone(ctx, func() error {
		if _, ok := w.(targets.Breaker); ok {
			return targets.Break(w)
		}
		return stored.Abort()
	})
	encW, err := wrapEncrypt(stored, encryptionFor(job, e.secrets))
	if err != nil {
		stopAbort()
		_ = abortWriter(stored)
		out = fail("encrypt", err)
		out.path = e.removePartial(ctx, runID, target, w, relPath, false)
		return out, nil, nil
	}

	e.logf(ctx, runID, "info", "streaming %d source(s) → %s", len(job.Sources), relPath)
	progress := &progressWriter{w: encW, op: op, step: StepArchive, act: act}
	if plan != nil {
		_, err = e.streamCluster(ctx, runID, job, plan, progress)
		scaleBackNow()
	} else {
		_, err = e.streamSources(ctx, job.Sources, guardedVolumes{hostTarget, guard, job.HostID}, progress)
	}
	if err != nil {
		stopAbort()
		_ = abortWriter(encW)
		out = fail("stream sources", err)
		out.path = e.removePartial(ctx, runID, target, w, relPath, false)
		return out, nil, nil
	}
	if err := encW.Close(); err != nil {
		stopAbort()
		out = fail("finish upload", err)
		out.path = e.removePartial(ctx, runID, target, w, relPath, true)
		return out, nil, nil
	}
	if !stopAbort() {
		// Cancelled or stalled while the upload was closing: the abort may
		// have cut it short, so the archive is not trusted.
		out = fail("finish upload", context.Cause(ctx))
		out.path = e.removePartial(ctx, runID, target, w, relPath, true)
		return out, nil, nil
	}
	sum := hex.EncodeToString(hasher.Sum(nil))
	e.logf(ctx, runID, "info", "wrote %d bytes, sha256=%s", stored.n, sum[:12])
	op.StepDone(StepArchive, operations.HumanBytes(stored.n)+" written")
	op.StepStart(StepVerify, "")
	if err := readBack(ctx, target, relPath, stored.n, sum, act); err != nil {
		if cause := stopCause(ctx); cause != nil {
			err = fmt.Errorf("read back: %w", cause)
		}
		e.logf(ctx, runID, "error", "%s", err)
		op.StepFail(StepVerify, err)
		out = runOutcome{status: StatusFailed, size: stored.n, err: err}
		out.path = e.removePartial(ctx, runID, target, w, relPath, true)
		return out, nil, nil
	}
	e.logf(ctx, runID, "info", "read back %d bytes, sha256 matches", stored.n)
	op.StepDone(StepVerify, "checksum matches")
	e.recordHostKey(ctx, runID, target, loc)
	guard.finish(ctx)
	out = runOutcome{status: StatusSuccess, size: stored.n, path: relPath, sum: sum}
	// Stopped services had no task that could move; where they start
	// again is not a move during the backup.
	if plan != nil && len(stopped) == 0 {
		if moved := e.recheckCluster(ctx, runID, plan); moved != nil {
			out.status, out.err = StatusSuccessWithWarnings, moved
		}
	}
	return out, target, loc
}

// withWarnings turns a successful outcome into success_with_warnings when
// warns is not empty; a failed run keeps its status and names them too.
func withWarnings(out runOutcome, warns []string) runOutcome {
	if len(warns) == 0 {
		return out
	}
	msg := strings.Join(warns, "; ")
	switch out.status {
	case StatusFailed, StatusSuccessWithWarnings:
		out.err = fmt.Errorf("%w; %s", out.err, msg)
	case StatusSuccess:
		out.status, out.err = StatusSuccessWithWarnings, errors.New(msg)
	}
	return out
}

// runPostHooks uses a context that survives cancellation of the run: a
// service stopped by a pre-hook must come back up either way.
func (e *Executor) runPostHooks(ctx context.Context, runID int64, hostTarget hostBackupTarget, job *Job, guard *ownVolumeGuard, out runOutcome) runOutcome {
	op := operations.FromContext(ctx)
	if len(job.PostHooks) == 0 {
		op.StepSkip(StepPostHooks, "none configured")
	} else {
		op.StepStart(StepPostHooks, "")
	}
	ran, err := e.runHooks(context.WithoutCancel(ctx), runID, "post", hostTarget, job.PostHooks, guard)
	switch {
	case len(job.PostHooks) == 0:
	case err != nil:
		op.StepWarn(StepPostHooks, err.Error())
	default:
		op.StepDone(StepPostHooks, fmt.Sprintf("%d ran", ran))
	}
	if err == nil || out.status != StatusSuccess {
		return out
	}
	e.logf(ctx, runID, "warn", "post-hooks failed, the archive is complete and restorable: %s", err)
	out.status = StatusSuccessWithWarnings
	out.err = fmt.Errorf("post-hooks: %w", err)
	return out
}

// cleanupTimeout bounds retention and partial-file deletes, which run
// after the caller may have gone away; a stalled target must not keep
// them alive forever.
const cleanupTimeout = 10 * time.Minute

// removePartial deletes what a failed run wrote. Targets that upload on
// Close published nothing when the run was aborted before Close (closed
// false). Returns the path to keep on the run when the file could not be
// deleted, so the retention pass retries.
func (e *Executor) removePartial(ctx context.Context, runID int64, target targets.Target, w io.WriteCloser, relPath string, closed bool) string {
	if _, ok := w.(targets.Aborter); ok && !closed {
		e.logf(ctx, runID, "info", "the target dropped the unfinished upload of %s", relPath)
		return ""
	}
	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	err := target.Delete(dctx, relPath)
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		e.logf(ctx, runID, "info", "deleted the partial archive %s", relPath)
		return ""
	}
	e.logf(ctx, runID, "warn", "could not delete partial archive %s: %s", relPath, err)
	return relPath
}

// notifyRun tells the job's audience about runs that need a look. A clean
// run sends nothing: scheduled jobs would fill the bell, and the run is
// listed under Activity as a finished operation.
func (e *Executor) notifyRun(ctx context.Context, job *Job, runID int64, out runOutcome) {
	if e.notifs == nil || out.status == StatusSuccess {
		return
	}
	in := runNotification(job, runID)
	switch out.status {
	case StatusSuccessWithWarnings:
		in.Kind, in.Severity = notifications.KindBackupOK, notifications.SevWarning
		in.Title = "Backup completed with warnings: " + job.Name
		in.Body = out.err.Error()
	default:
		in.Kind, in.Severity = notifications.KindBackupFail, notifications.SevError
		in.Title = "Backup failed: " + job.Name
		in.Body = "Run failed"
		if out.err != nil {
			in.Body = out.err.Error()
		}
		if errors.Is(out.err, operations.ErrCancelled) {
			in.Severity = notifications.SevWarning
			in.Title = "Backup cancelled: " + job.Name
		}
	}
	_, _ = e.notifs.Emit(ctx, in)
}

// runNotification addresses a run notification to the users who may open
// the run.
func runNotification(job *Job, runID int64) notifications.EmitInput {
	in := jobNotification(job)
	in.Link = fmt.Sprintf("/backups/runs/%d", runID)
	return in
}

// jobNotification addresses a notification about a job: unscoped admins
// for system jobs, otherwise backup viewers whose scope covers the job's
// host.
func jobNotification(job *Job) notifications.EmitInput {
	in := notifications.EmitInput{
		Perm:   rbac.PermBackupsView,
		HostID: defaultStr(job.HostID, "local"),
	}
	if job.ClusterID != "" {
		res := rbac.Resource{ClusterID: job.ClusterID}
		if len(job.Sources) == 1 && job.Sources[0].Type == "stack" {
			res.StackName = job.Sources[0].Name
		}
		in.HostID, in.AnyOf = "", []rbac.Resource{res}
	}
	if HasSystemSource(job.Sources) {
		in.Perm = rbac.PermSystemUpdate
		in.Unscoped = true
	}
	return in
}

func defaultStr(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}

// streamSources writes the tar stream for the (single) source into w.
// validateJob enforces exactly one source per job at the API boundary,
// so multi-source jobs never reach this point — they're rejected on
// CreateJob/UpdateJob with a clear "one source per job" error. P.13.5.
func (e *Executor) streamSources(ctx context.Context, sources []Source, hostTarget hostBackupTarget, w io.Writer) (int64, error) {
	var total int64
	if len(sources) != 1 {
		return 0, fmt.Errorf("expected exactly one source, got %d (validateJob should have rejected this)", len(sources))
	}

	src := sources[0]
	switch src.Type {
	case "volume":
		rc, err := hostTarget.VolumeTar(ctx, src.Name)
		var missing *docker.VolumeNotFoundError
		if errors.As(err, &missing) {
			return 0, err
		}
		if err != nil {
			return 0, fmt.Errorf("tar volume %s: %w", src.Name, err)
		}
		defer rc.Close()
		n, err := io.Copy(w, rc)
		total += n
		return total, err
	case "stack":
		// Tar the on-disk stack dir (central server) AND every named
		// volume the compose references (pulled from hostTarget — the
		// stack's deployment host, which may be a remote agent).
		dir, err := e.stacks.Dir(src.Name)
		if err != nil {
			return 0, fmt.Errorf("stack dir: %w", err)
		}
		env, err := e.stackEnv(ctx, dir, src.Name)
		if err != nil {
			return 0, err
		}
		return tarStackWithVolumes(ctx, hostTarget, stackFiles(e.docker), dir, src.Name, env, w)
	case "system":
		// System backup always lives on the central server, not on any
		// agent. Host routing is irrelevant here.
		return tarSystem(ctx, e.db, e.paths, stackFiles(e.docker), w)
	default:
		return 0, fmt.Errorf("%w: %s", ErrUnknownSourceType, src.Type)
	}
}

// stackEnv resolves the stack's variables the way a deploy does, so
// volume names with ${VAR} match the volumes on the host: the global
// variables, overridden by the stack's .env (also an encrypted one). The
// override is the one the last successful deploy named, else the stack's
// default override, as long as its file still exists.
func (e *Executor) stackEnv(ctx context.Context, dir, name string) (stackEnv, error) {
	var out stackEnv
	detail, err := e.stacks.Get(name)
	var held *stacks.LinkError
	if errors.As(err, &held) {
		// The archive stores links as links, so only the variables are
		// missing here; without any in the compose file nothing depends
		// on them.
		if d := e.stacks.GetHeld(held); d.Compose != "" && !strings.Contains(d.Compose, "$") {
			detail, err = d, nil
		}
	}
	if err != nil {
		return out, fmt.Errorf("read stack %s: %w", name, err)
	}
	out.Env = detail.Env
	if e.globals != nil {
		vars, err := e.globals(ctx)
		if err != nil {
			return out, fmt.Errorf("read global environment: %w", err)
		}
		if out.Env, err = deploy.MergeGlobalEnv(vars, detail.Env); err != nil {
			return out, err
		}
	}
	if e.db != nil {
		last, err := stacks.NewHistoryStore(e.db).LastEnvironment(ctx, name)
		if err != nil {
			return out, fmt.Errorf("read deploy history: %w", err)
		}
		if overrideExists(dir, last) {
			out.Override = last
			return out, nil
		}
	}
	if def := deploy.ActiveOverride(dir); overrideExists(dir, def) {
		out.Override = def
	}
	return out, nil
}

func overrideExists(dir, name string) bool {
	if name == "" || compose.ValidateEnvironmentName(name) != nil {
		return false
	}
	_, err := os.Stat(filepath.Join(dir, "compose."+name+".yaml"))
	return err == nil
}

// stackFiles returns the helper for stack files of other users, nil
// without Docker.
func stackFiles(d *docker.Client) *stackhelper.Helper {
	if d == nil {
		return nil
	}
	return stackhelper.New(d.Raw())
}

// runHooks runs the hooks in order and stops at the first failure.
// guard is asked right before each hook: its container may have been
// replaced since the job was saved. Returns how many hooks completed
// successfully.
func (e *Executor) runHooks(ctx context.Context, runID int64, phase string, hostTarget hostBackupTarget, hooks []Hook, guard *ownVolumeGuard) (int, error) {
	if len(hooks) == 0 || hostTarget == nil {
		return 0, nil
	}
	ran := 0
	e.logf(ctx, runID, "info", "%s-hooks: %d to run", phase, len(hooks))
	for _, h := range hooks {
		if h.Container == "" || len(h.Cmd) == 0 {
			continue
		}
		// A cancel or stall stops the run between hooks, never inside one:
		// docker cannot stop an exec, so the hook would finish unseen and
		// the post-hooks would not know it ran.
		if cause := stopCause(ctx); cause != nil {
			return ran, cause
		}
		if err := guard.checkHook(ctx, hostTarget, h); err != nil {
			e.logf(ctx, runID, "error", "%s-hook refused: %s", phase, err)
			return ran, err
		}
		if h.Service != "" {
			e.logf(ctx, runID, "info", "%s-hook: service=%s container=%.12s cmd=%s",
				phase, h.Service, h.Container, strings.Join(h.Cmd, " "))
		} else {
			e.logf(ctx, runID, "info", "%s-hook: container=%s cmd=%s",
				phase, h.Container, strings.Join(h.Cmd, " "))
		}
		hookCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
		out, exitCode, err := hostTarget.ContainerExec(hookCtx, h.Container, h.Cmd)
		cancel()
		// Capture up to ~16KB of output across stream types so noisy
		// hooks don't blow the run-log table. Split on lines so the UI
		// can render them as ordered entries.
		if len(out) > 0 {
			snippet := out
			if len(snippet) > 16*1024 {
				snippet = snippet[:16*1024]
				e.logf(ctx, runID, "info", "%s-hook output truncated at 16 KB", phase)
			}
			for _, line := range strings.Split(strings.TrimRight(string(snippet), "\n"), "\n") {
				if line == "" {
					continue
				}
				stream := "hook_stdout"
				if exitCode != 0 || err != nil {
					stream = "hook_stderr"
				}
				e.logf(ctx, runID, stream, "%s", line)
			}
		}
		if err != nil {
			e.logf(ctx, runID, "error", "%s-hook exec error: %s", phase, err)
			return ran, fmt.Errorf("exec %s: %w", h.Container, err)
		}
		if exitCode != 0 {
			e.logf(ctx, runID, "error", "%s-hook exit code %d", phase, exitCode)
			return ran, fmt.Errorf("exec %s exit %d", h.Container, exitCode)
		}
		ran++
	}
	return ran, nil
}

// resolveHost returns a hostBackupTarget for the job's host_id. Empty
// or "local" returns a wrapper around the central docker client.
// Anything else is looked up in the host registry (agent connection).
func (e *Executor) resolveHost(hostID string) (hostBackupTarget, error) {
	if hostID == "" || hostID == "local" {
		if e.docker == nil {
			return nil, fmt.Errorf("local docker unavailable")
		}
		return &localBackupTarget{dc: e.docker}, nil
	}
	if e.hosts == nil {
		return nil, fmt.Errorf("host registry not configured — backup of remote hosts unavailable")
	}
	return e.hosts.Pick(hostID)
}

// waitForHost polls for an offline agent until it connects, agentWait
// passes or the run is cancelled.
func (e *Executor) waitForHost(ctx context.Context, runID int64, hostID string) (hostBackupTarget, error) {
	e.logf(ctx, runID, "info", "agent %s is not connected; waiting up to %s for it", hostID, agentWait)
	for waited := time.Duration(0); waited < agentWait; waited += agentPoll {
		select {
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		case <-e.after(agentPoll):
		}
		resolved, err := e.resolveHost(hostID)
		if !errors.Is(err, host.ErrAgentOffline) {
			if err == nil {
				e.logf(ctx, runID, "info", "agent %s connected", hostID)
			}
			return resolved, err
		}
	}
	return nil, fmt.Errorf("%w (waited %s)", host.ErrAgentOffline, agentWait)
}

// errJobChanged ends a run whose job was deleted, disabled or moved to
// another host while it waited for its agent.
var errJobChanged = errors.New("the job was deleted, disabled or moved to another host while the run waited")

// reloadJob replaces job with its current settings after a wait, so an
// edit made meanwhile applies to the run.
func (e *Executor) reloadJob(ctx context.Context, job *Job) error {
	fresh, err := e.store.getJob(ctx, job.ID)
	if errors.Is(err, ErrJobNotFound) {
		return errJobChanged
	}
	if err != nil {
		return err
	}
	if !fresh.Enabled || fresh.HostID != job.HostID {
		return errJobChanged
	}
	*job = *fresh
	return nil
}

// waitingForHost reports whether a run of the job waits for its agent.
func (e *Executor) waitingForHost(jobID int64) bool {
	_, ok := e.waiting.Load(jobID)
	return ok
}

// localBackupTarget adapts the central docker client to hostBackupTarget.
type localBackupTarget struct {
	dc *docker.Client
}

func (l *localBackupTarget) VolumeTar(ctx context.Context, name string) (io.ReadCloser, error) {
	return tarVolume(ctx, l.dc, name)
}

func (l *localBackupTarget) VolumeImport(ctx context.Context, name string, src io.Reader, replace bool, needBytes int64) error {
	return untarVolume(ctx, l.dc, name, src, replace, needBytes)
}

func (l *localBackupTarget) VolumeInUse(ctx context.Context, name string) ([]string, error) {
	// Paused and restarting containers come back while the volume is
	// rewritten, so only stopped ones don't count.
	list, err := l.dc.Raw().ContainerList(ctx, client.ContainerListOptions{
		All:     true,
		Filters: client.Filters{}.Add("volume", name),
	})
	if err != nil {
		return nil, err
	}
	active := list.Items[:0]
	for _, c := range list.Items {
		if c.State != container.StateExited && c.State != container.StateDead && c.State != container.StateCreated {
			active = append(active, c)
		}
	}
	return containerNames(active), nil
}

func containerNames(list []container.Summary) []string {
	out := make([]string, 0, len(list))
	for _, c := range list {
		name := c.ID
		if len(c.Names) > 0 {
			name = strings.TrimPrefix(c.Names[0], "/")
		}
		out = append(out, name)
	}
	return out
}

func (l *localBackupTarget) ContainerExec(ctx context.Context, containerID string, cmd []string) ([]byte, int, error) {
	return docker.RunExec(ctx, l.dc.Raw(), containerID, cmd, 1<<20)
}

// recordHostKey stores the SFTP host key the run trusted in its location,
// so the archive can still be read from this server after the target
// moves.
func (e *Executor) recordHostKey(ctx context.Context, runID int64, t targets.Target, loc *RunLocation) {
	hk, ok := t.(interface{ HostKey() string })
	if !ok || loc == nil || loc.Type != "sftp" || hk.HostKey() == "" {
		return
	}
	if have, _ := loc.Config["host_key"].(string); have != "" {
		return
	}
	loc.Config["host_key"] = hk.HostKey()
	if err := e.store.setRunLocation(ctx, runID, loc); err != nil {
		slog.Warn("backup record run host key", "run", runID, "err", err)
	}
}

// applyRetention deletes archives beyond the newest RetentionCount and
// older than RetentionDays (0 disables a rule). It works from the job's
// own run records, never from a listing of the target, and always keeps
// the newest archive. Each archive is deleted where its run wrote it.
// Leftover partial files of failed runs go too.
func (e *Executor) applyRetention(ctx context.Context, runID int64, job *Job, target targets.Target, loc *RunLocation) {
	partial, err := e.store.partialRuns(ctx, job.ID)
	if err != nil {
		e.logf(ctx, runID, "warn", "retention: %s", err)
		return
	}
	for _, r := range partial {
		if err := e.deleteArchive(ctx, job, target, loc, r, true); err != nil {
			e.logf(ctx, runID, "warn", "retention: delete partial archive of run %d: %s", r.ID, err)
		}
	}
	if job.RetentionCount <= 0 && job.RetentionDays <= 0 {
		return
	}
	kept, err := e.store.keptRuns(ctx, job.ID)
	if err != nil {
		e.logf(ctx, runID, "warn", "retention: %s", err)
		return
	}
	maxAge := labtime.Scale(time.Duration(job.RetentionDays) * 24 * time.Hour)
	now := time.Now()
	for i, r := range kept {
		if i == 0 {
			continue
		}
		drop := job.RetentionCount > 0 && i >= job.RetentionCount
		if job.RetentionDays > 0 && r.FinishedAt != nil && now.Sub(*r.FinishedAt) > maxAge {
			drop = true
		}
		if !drop {
			continue
		}
		if err := e.deleteArchive(ctx, job, target, loc, r, false); err != nil {
			var gone *markedMissingError
			if errors.As(err, &gone) {
				e.logf(ctx, runID, "warn", "retention: %s; the run is listed as archive missing", gone.reason)
				continue
			}
			e.logf(ctx, runID, "warn", "retention: delete %s: %s", r.TargetPath, err)
			continue
		}
		e.logf(ctx, runID, "info", "retention: removed archive of run %d (%s)", r.ID, r.TargetPath)
	}
}

// deleteArchive removes a run's archive from where the run wrote it. cur
// is the job's target now, at location curLoc. A run whose target can't
// be opened any more stays unpruned, so its archive is never forgotten;
// one whose archive isn't where it was looked for is listed as archive
// missing. A failed run's partial file may never have been written, so
// not finding it is fine.
func (e *Executor) deleteArchive(ctx context.Context, job *Job, cur targets.Target, curLoc *RunLocation, r Run, partial bool) error {
	t := cur
	var other *targets.StoredTarget
	if r.Location != nil && !sameRunLocation(r.Location, curLoc) {
		if r.Location.TargetID > 0 {
			// Without a stored target, targetAt says what is wrong.
			other, _ = e.store.targets().Get(ctx, r.Location.TargetID)
		}
		if other != nil && e.failedTargets.recent(other) {
			return fmt.Errorf("backup target %q failed within the last hour, so run %d stays listed until it is tried again", other.Name, r.ID)
		}
		at, err := targetAt(ctx, e.store, e.notices, &r, job, r.Location)
		if err != nil {
			return err
		}
		t = at
	}
	// Where the run wrote is a guess, so only a file with its hash goes.
	del := func(t targets.Target) error {
		if !partial && guessed(&r) && r.SHA256 != "" {
			match, err := holdsArchive(ctx, t, &r)
			if err != nil {
				return err
			}
			if !match {
				return errOtherFile
			}
		}
		return t.Delete(ctx, r.TargetPath)
	}
	err := del(t)
	if other != nil {
		e.failedTargets.note(ctx, other, err)
	}
	if (errors.Is(err, fs.ErrNotExist) || errors.Is(err, errOtherFile)) && t != cur && r.Location.Inferred {
		err = del(cur)
	}
	switch {
	case errors.Is(err, errOtherFile):
		return fmt.Errorf("the file at %s is not the archive of run %d, so it is kept and the run stays listed", r.TargetPath, r.ID)
	case errors.Is(err, fs.ErrNotExist) && partial: // nothing to delete; prune below
	case errors.Is(err, fs.ErrNotExist) && guessed(&r):
		where := "the job's target"
		if curLoc != nil {
			where = curLoc.describe()
		}
		reason, isGone, gerr := guessedArchiveGone(ctx, e.store, e.notices, &r, job, where, &e.failedTargets)
		switch {
		case gerr != nil:
			return gerr
		case isGone:
			return e.markMissing(ctx, r.ID, reason)
		case r.Location == nil:
			return fmt.Errorf("archive of run %d is not on the job's target; it was written before Dockmesh recorded where runs go and may still be at an earlier location of the target, so the run stays listed", r.ID)
		}
		return fmt.Errorf("archive of run %d is not at %s, so the run stays listed", r.ID, r.Location.describe())
	case errors.Is(err, fs.ErrNotExist):
		return e.markMissing(ctx, r.ID, fmt.Sprintf("archive %s of run %d is not at %s, where it was written; it was moved or deleted outside Dockmesh", r.TargetPath, r.ID, r.Location.describe()))
	case err != nil:
		return err
	}
	return e.store.markPruned(ctx, r.ID)
}

var errOtherFile = errors.New("file does not match the run's archive")

// markedMissingError reports a run retention found without its archive
// and listed as archive missing.
type markedMissingError struct{ reason string }

func (e *markedMissingError) Error() string { return e.reason }

func (e *Executor) markMissing(ctx context.Context, runID int64, reason string) error {
	if err := e.store.markArchiveMissing(ctx, runID, reason); err != nil {
		return fmt.Errorf("%s; listing the run as archive missing failed: %w", reason, err)
	}
	return &markedMissingError{reason: reason}
}

// -----------------------------------------------------------------------------
// helpers
// -----------------------------------------------------------------------------

// countingWriter counts and hashes the bytes stored on the target.
type countingWriter struct {
	w   io.WriteCloser
	h   hash.Hash
	n   int64
	act *activity
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	c.h.Write(p[:n])
	if n > 0 {
		c.act.touch()
	}
	return n, err
}

func (c *countingWriter) Close() error { return c.w.Close() }
func (c *countingWriter) Abort() error { return abortWriter(c.w) }

func relativePath(job *Job, runID int64) string {
	stamp := time.Now().UTC().Format("20060102-150405")
	ext := ".tar.gz"
	if job.Encrypt {
		ext += ".age"
	}
	return fmt.Sprintf("%s/%s-r%d%s", jobPrefix(job), stamp, runID, ext)
}

// jobPrefix is keyed by the job ID: names can collide once sanitized and
// can change. The slug is only there for people browsing the target.
func jobPrefix(job *Job) string {
	dir := strconv.FormatInt(job.ID, 10)
	if slug := sanitize(job.Name); slug != "" {
		dir += "-" + slug
	}
	return "jobs/" + dir
}

func sanitize(s string) string {
	// Replace anything that isn't a-z0-9- with -.
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-':
			out = append(out, c)
		case c >= 'A' && c <= 'Z':
			out = append(out, c+32)
		default:
			out = append(out, '-')
		}
	}
	return strings.Trim(string(out), "-")
}

func encryptionFor(job *Job, sec *secrets.Service) *secrets.Service {
	if !job.Encrypt {
		return nil
	}
	return sec
}

// startOp records the operation of a run. Scheduled runs have no actor.
func (e *Executor) startOp(ctx context.Context, job *Job, runID int64) *operations.Op {
	if e.ops == nil {
		return nil
	}
	spec := operations.Spec{
		Kind:      operations.KindBackupRun,
		Target:    job.Name,
		Ref:       operations.BackupRunRef(runID),
		HostID:    runHostID(job),
		AdminOnly: HasSystemSource(job.Sources),
		Actor:     operations.ActorFromContext(ctx),
		Steps:     runSteps,
	}
	if len(job.Sources) == 1 && job.Sources[0].Type == "stack" {
		spec.Stack = job.Sources[0].Name
	}
	spec.Secrets = e.sourceSecrets(job.Sources)
	return e.ops.Start(ctx, spec)
}

// sourceSecrets returns the .env values of the stacks a job backs up;
// hook output may print them.
func (e *Executor) sourceSecrets(sources []Source) []string {
	if e.stacks == nil {
		return nil
	}
	var out []string
	for _, src := range sources {
		if src.Type != "stack" {
			continue
		}
		out = append(out, operations.EnvValues(e.stacks.EnvToMask(src.Name))...)
	}
	return out
}

// progressWriter reports the bytes archived so far to the operation; the
// total is unknown until the sources are read to the end.
type progressWriter struct {
	w    io.Writer
	op   *operations.Op
	step string
	act  *activity
	n    int64
	last time.Time
}

func (p *progressWriter) Write(b []byte) (int, error) {
	n, err := p.w.Write(b)
	p.n += int64(n)
	if n > 0 {
		p.act.touch()
	}
	if p.op != nil && time.Since(p.last) >= time.Second {
		p.last = time.Now()
		p.op.StepDetail(p.step, operations.HumanBytes(p.n)+" archived")
	}
	return n, err
}
