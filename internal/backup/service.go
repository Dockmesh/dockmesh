package backup

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/backup/targets"
	"github.com/dockmesh/dockmesh/internal/cronsched"
	"github.com/dockmesh/dockmesh/internal/deploy"
	"github.com/dockmesh/dockmesh/internal/docker"
	"github.com/dockmesh/dockmesh/internal/notices"
	"github.com/dockmesh/dockmesh/internal/notifications"
	"github.com/dockmesh/dockmesh/internal/operations"
	"github.com/dockmesh/dockmesh/internal/secrets"
	"github.com/dockmesh/dockmesh/internal/stacks"
	"github.com/robfig/cron/v3"
)

// Service is the public facade for the backup subsystem. It owns the
// store, executor, and a cron scheduler that fires Run() on jobs whose
// schedule expression matches.
type Service struct {
	store   *store
	exec    *Executor
	docker  *docker.Client
	stacks  *stacks.Manager
	secrets *secrets.Service
	paths   SystemPaths

	mu       sync.Mutex
	cron     *cron.Cron
	started  bool
	tzName   string // backups.timezone; empty = server time zone
	entryIDs map[int64]cron.EntryID
	running  map[int64]bool
	stopping bool

	restoreMu    sync.Mutex
	restoring    map[string]bool
	restoreSlots int

	// runCtx is cancelled on Stop.
	runCtx    context.Context
	cancelRun context.CancelFunc
	runs      sync.WaitGroup

	notices *notices.Service
	ops     *operations.Service
}

// SetOperations records every run and restore as an operation.
func (s *Service) SetOperations(o *operations.Service) {
	s.ops = o
	s.exec.ops = o
}

// SetNotices wires action-required notices (SFTP host keys).
func (s *Service) SetNotices(n *notices.Service) {
	s.notices = n
	s.exec.notices = n
}

func NewService(db *sql.DB, dc *docker.Client, sm *stacks.Manager, sec *secrets.Service, paths SystemPaths) *Service {
	st := newStore(db, sec)
	runCtx, cancel := context.WithCancel(context.Background())
	return &Service{
		store:     st,
		exec:      newExecutor(st, db, dc, nil, sm, sec, paths),
		docker:    dc,
		stacks:    sm,
		secrets:   sec,
		paths:     paths,
		cron:      newCron(time.Local),
		entryIDs:  make(map[int64]cron.EntryID),
		running:   make(map[int64]bool),
		runCtx:    runCtx,
		cancelRun: cancel,
	}
}

// SetGlobalEnv gives stack backups the global variables, so volume names
// resolve as they do on deploy.
func (s *Service) SetGlobalEnv(g deploy.GlobalVars) { s.exec.globals = g }

// SetNotifier wires in the bell-icon notification center so each
// finished run emits a success/failure notification. Optional — nil
// means runs only land in the runs table + journald, no bell update.
func (s *Service) SetNotifier(n *notifications.Service) {
	s.exec.notifs = n
}

// SetHostResolver wires in the host registry post-construction so the
// executor can route per-job to local vs remote agents. Called by
// main.go after both backup and host registry are constructed (they
// can't be created in a single line — host registry needs the DB, backup
// registers restorers on host etc.). Optional: if never called, backup
// falls back to local-only behavior with a clear error on non-local
// host_id values.
func (s *Service) SetHostResolver(hr hostResolver) {
	s.exec.hosts = hr
}

// VolumeIO archives and imports the volumes of one host.
type VolumeIO interface {
	VolumeTar(ctx context.Context, name string) (io.ReadCloser, error)
	VolumeImport(ctx context.Context, name string, src io.Reader, replace bool, needBytes int64) error
}

// VolumeIO returns host hostID's volume archive and import, the same
// helpers backups and restores use there.
func (s *Service) VolumeIO(hostID string) (VolumeIO, error) {
	return s.exec.resolveHost(hostID)
}

// -----------------------------------------------------------------------------
// public API used by handlers
// -----------------------------------------------------------------------------

func (s *Service) ListJobs(ctx context.Context) ([]Job, error) {
	jobs, err := s.store.listJobs(ctx)
	for i := range jobs {
		jobs[i].NextRunAt = s.nextRun(jobs[i].ID)
	}
	return jobs, err
}

// UnencryptableJobs lists enabled jobs set to encrypt while secrets
// encryption is off; their runs fail instead of writing plaintext.
func (s *Service) UnencryptableJobs(ctx context.Context) ([]string, error) {
	if s.canEncrypt() {
		return nil, nil
	}
	jobs, err := s.store.listJobs(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, j := range jobs {
		if j.Enabled && j.Encrypt {
			out = append(out, j.Name)
		}
	}
	return out, nil
}

func (s *Service) GetJob(ctx context.Context, id int64) (*Job, error) {
	j, err := s.store.getJob(ctx, id)
	if err == nil {
		j.NextRunAt = s.nextRun(id)
	}
	return j, err
}

// Targets returns the saved-target store, sharing the job store's key.
func (s *Service) Targets() *targets.TargetStore { return s.store.targets() }

// DefaultLocalPath is the directory the wizards suggest for a local target.
func (s *Service) DefaultLocalPath() string {
	return targets.DefaultLocalDir(s.paths.DataDir)
}

func (s *Service) canEncrypt() bool { return canEncrypt(s.secrets) }

func canEncrypt(sec *secrets.Service) bool { return sec != nil && sec.Enabled() }

// checkJobInput applies the save-time rules that depend on the server:
// encryption needs secrets (a disabled job may keep the flag, so it can
// still be switched off). Local paths are checked when the target is built.
func (s *Service) checkJobInput(in JobInput) error {
	if in.Encrypt && in.Enabled && !s.canEncrypt() {
		return ErrEncryptUnavailable
	}
	return nil
}

func (s *Service) CreateJob(ctx context.Context, in JobInput) (*Job, error) {
	if err := validateJob(in); err != nil {
		return nil, err
	}
	if err := s.checkJobName(ctx, 0, in); err != nil {
		return nil, err
	}
	if err := s.checkJobInput(in); err != nil {
		return nil, err
	}
	if err := s.attachTarget(ctx, &in, nil); err != nil {
		return nil, err
	}
	in.approvedOwn = s.ownVolumesOf(ctx, in)
	id, err := s.store.createJob(ctx, in)
	if err != nil {
		return nil, err
	}
	j, err := s.store.getJob(ctx, id)
	if err != nil {
		return nil, err
	}
	_ = s.schedule(j)
	return j, nil
}

func (s *Service) UpdateJob(ctx context.Context, id int64, in JobInput) (*Job, error) {
	if !in.Enabled {
		cur, err := s.store.getJob(ctx, id)
		if err != nil {
			return nil, err
		}
		if onlyEnabledChanged(cur, in) {
			return s.SetJobEnabled(ctx, id, false)
		}
	}
	if err := validateJob(in); err != nil {
		return nil, err
	}
	if err := s.checkJobName(ctx, id, in); err != nil {
		return nil, err
	}
	if err := s.checkJobInput(in); err != nil {
		return nil, err
	}
	prev, err := s.store.getJob(ctx, id)
	if err != nil {
		return nil, err
	}
	if prev.ClusterID != in.ClusterID {
		return nil, ErrJobKindChanged
	}
	// Keeping the inline target would save it without the credential that
	// can't be decrypted, losing it even once the key is back.
	if in.TargetID == 0 && len(prev.unreadable) > 0 {
		m, _ := in.TargetConfig.(map[string]any)
		for _, k := range prev.unreadable {
			if v, _ := m[k].(string); v == "" {
				return nil, targets.ErrCredentialsUnreadable
			}
		}
	}
	if err := s.attachTarget(ctx, &in, prev); err != nil {
		return nil, err
	}
	if err := s.prepareJobSwitch(ctx, prev, in.TargetID); err != nil {
		return nil, err
	}
	in.approvedOwn = s.ownVolumesOf(ctx, in)
	if err := s.store.updateJob(ctx, id, in, prev.TargetID != in.TargetID); err != nil {
		return nil, err
	}
	if in.SavedByAdmin != nil && *in.SavedByAdmin {
		resolveOwnVolumeNotice(ctx, s.notices, id)
	}
	j, err := s.store.getJob(ctx, id)
	if err != nil {
		return nil, err
	}
	if prev.TargetID != j.TargetID {
		if j.RunsAtPreviousLocation, err = s.runsElsewhere(ctx, j); err != nil {
			slog.Warn("backup count runs at the previous target", "job", j.Name, "err", err)
		}
	}
	_ = s.schedule(j)
	return j, nil
}

// SetJobEnabled changes only the enabled flag and skips the save-time
// checks, so a job stored before those checks existed can always be
// turned off.
func (s *Service) SetJobEnabled(ctx context.Context, id int64, enabled bool) (*Job, error) {
	j, err := s.store.getJob(ctx, id)
	if err != nil {
		return nil, err
	}
	if enabled && j.Encrypt && !s.canEncrypt() {
		return nil, ErrEncryptUnavailable
	}
	if err := s.store.setJobEnabled(ctx, id, enabled); err != nil {
		return nil, err
	}
	j.Enabled = enabled
	if !enabled {
		resolveOwnVolumeNotice(ctx, s.notices, id)
	}
	_ = s.schedule(j) //nolint:contextcheck // scheduled runs outlive the request
	return j, nil
}

// onlyEnabledChanged reports whether in is cur with a different enabled
// flag and nothing else changed.
func onlyEnabledChanged(cur *Job, in JobInput) bool {
	same := JobInput{
		Name: cur.Name, HostID: cur.HostID, TargetType: cur.TargetType, TargetConfig: cur.TargetConfig,
		Sources: cur.Sources, Schedule: cur.Schedule, RetentionCount: cur.RetentionCount,
		RetentionDays: cur.RetentionDays, Encrypt: cur.Encrypt, PreHooks: cur.PreHooks,
		PostHooks: cur.PostHooks, Enabled: in.Enabled, ClusterID: cur.ClusterID, SharedVolumes: cur.SharedVolumes,
		StopServices: cur.StopServices,
	}
	a, errA := json.Marshal(normalizeInput(same))
	b, errB := json.Marshal(normalizeInput(in))
	return errA == nil && errB == nil && bytes.Equal(a, b)
}

func normalizeInput(in JobInput) JobInput {
	if in.HostID == "" {
		in.HostID = "local"
	}
	if len(in.Sources) == 0 {
		in.Sources = nil
	}
	if len(in.SharedVolumes) == 0 {
		in.SharedVolumes = nil
	}
	if len(in.PreHooks) == 0 {
		in.PreHooks = nil
	}
	if len(in.PostHooks) == 0 {
		in.PostHooks = nil
	}
	return in
}

// checkJobName rejects names that would share an archive directory with
// another job, which keeps folders on the target unambiguous for people
// browsing them. The system job's directory is reserved for jobs with a
// system source. id is 0 on create.
func (s *Service) checkJobName(ctx context.Context, id int64, in JobInput) error {
	dir := sanitize(in.Name)
	if dir == "" {
		return errors.New("job name needs at least one letter or digit")
	}
	if dir == sanitize(DefaultSystemJobName) && !HasSystemSource(in.Sources) {
		return fmt.Errorf("job name %q is reserved for the system backup job", in.Name)
	}
	jobs, err := s.store.listJobs(ctx)
	if err != nil {
		return err
	}
	for _, j := range jobs {
		if j.ID != id && sanitize(j.Name) == dir {
			return fmt.Errorf("job name %q would share its archive folder with job %q; pick another name", in.Name, j.Name)
		}
	}
	return nil
}

// JobsUsingTarget lists the jobs, deleted ones included, that write to a
// saved target. Changing the target changes where all of them write.
func (s *Service) JobsUsingTarget(ctx context.Context, targetID int64) ([]Job, error) {
	return s.store.jobsUsingTarget(ctx, targetID)
}

// TargetHoldsOwnVolumes reports whether a kept archive on the target is
// known to hold one of Dockmesh's own volumes.
func (s *Service) TargetHoldsOwnVolumes(ctx context.Context, targetID int64) (bool, error) {
	return s.store.keptRunHoldsOwn(ctx, "target_id", targetID)
}

// RevokeApprovals ends what an admin approved for the jobs that write to a
// target. It is for changes of the target by others: they could have left
// a volume out of a stack only while its jobs were checked.
func (s *Service) RevokeApprovals(ctx context.Context, targetID int64) error {
	return s.store.revokeApprovals(ctx, "target_id", targetID)
}

// RevokeJobApproval is RevokeApprovals for a job with its own target.
func (s *Service) RevokeJobApproval(ctx context.Context, jobID int64) error {
	return s.store.revokeApprovals(ctx, "id", jobID)
}

func (s *Service) DeleteJob(ctx context.Context, id int64) error {
	s.unschedule(id)
	if err := s.store.deleteJob(ctx, id); err != nil {
		return err
	}
	resolveOwnVolumeNotice(ctx, s.notices, id)
	return nil
}

// RunNow runs a job and blocks until it finishes.
func (s *Service) RunNow(ctx context.Context, id int64) (*Run, error) {
	j, err := s.store.getJob(ctx, id)
	if err != nil {
		return nil, err
	}
	if !s.claim(id) {
		return nil, ErrJobRunning
	}
	defer s.release(id)
	return s.exec.Run(ctx, j)
}

// StartRun starts a job in the background and returns its run record
// right away, so the run doesn't depend on the HTTP request that asked
// for it. Poll GetRun for the outcome.
func (s *Service) StartRun(ctx context.Context, id int64) (*Run, error) {
	j, err := s.store.getJob(ctx, id)
	if err != nil {
		return nil, err
	}
	if !s.claim(id) {
		return nil, ErrJobRunning
	}
	runID, err := s.exec.begin(ctx, j)
	if err != nil {
		s.release(id)
		return nil, err
	}
	s.runs.Add(1)
	go func() {
		defer s.runs.Done()
		defer s.release(id)
		_, _ = s.exec.complete(s.runCtx, j, runID)
	}()
	return s.store.getRun(ctx, runID)
}

func (s *Service) ListRuns(ctx context.Context, limit int) ([]Run, error) {
	return s.store.listRuns(ctx, limit)
}

// LatestRuns returns the most recent run of every job that has run.
func (s *Service) LatestRuns(ctx context.Context) ([]Run, error) {
	return s.store.latestRuns(ctx)
}

// GetRun returns a single run by id. Used by the run-detail drawer and
// the archive-download endpoint; the latter needs to assert the run
// succeeded (and exists) before streaming bytes.
func (s *Service) GetRun(ctx context.Context, id int64) (*Run, error) {
	run, err := s.store.getRun(ctx, id)
	if err != nil || run.ClusterID == "" {
		return run, err
	}
	if run.Copies, err = s.store.runCopies(ctx, id); err != nil {
		return nil, err
	}
	return run, nil
}

// SetClusterFacts lets jobs back up Swarm stacks and volumes across the
// nodes of a cluster.
func (s *Service) SetClusterFacts(f clusterFacts) { s.exec.cluster.Store(&clusterFactsRef{facts: f}) }

// SetStackScaler wires the scaling the stop option of cluster jobs uses.
func (s *Service) SetStackScaler(sc StackScaler) { s.exec.scaler.Store(&stackScalerRef{s: sc}) }

// PreviewCluster resolves where the volumes of a cluster job's source live
// right now, as a run would.
func (s *Service) PreviewCluster(ctx context.Context, in JobInput) (*ClusterPlan, error) {
	if in.ClusterID == "" {
		return nil, errors.New("cluster_id required")
	}
	if len(in.Sources) != 1 || HasSystemSource(in.Sources) {
		return nil, errors.New("a cluster job backs up exactly one stack or volume")
	}
	job := &Job{ClusterID: in.ClusterID, Sources: in.Sources, SharedVolumes: in.SharedVolumes}
	plan, _, err := s.exec.planJob(ctx, job)
	return plan, err
}

// RemoveMissingRun deletes a run whose archive was found missing, with
// its log. Any other run answers ErrArchivePresent.
func (s *Service) RemoveMissingRun(ctx context.Context, id int64) error {
	return s.store.removeMissingRun(ctx, id)
}

// RunLog returns the executor's captured log lines for one run in
// chronological order. Includes phase narration, hook stdout/stderr,
// and error lines. Used by the run-detail page's Log section.
func (s *Service) RunLog(ctx context.Context, id int64) ([]RunLogEntry, error) {
	return s.store.listRunLogs(ctx, id)
}

// ReadRun opens the archive for a saved run and returns a reader.
// Caller must Close() it. If the run was encrypted, the reader is
// wrapped so the consumer sees plaintext. Used by the verify-by-run
// endpoint so operators don't have to download archives manually.
func (s *Service) ReadRun(ctx context.Context, runID int64) (io.ReadCloser, error) {
	run, err := s.store.getRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	return s.openRun(ctx, run, nil)
}

// openRun opens a run's archive as plaintext. rawTap, when set, also
// receives the bytes exactly as they are stored on the target.
func (s *Service) openRun(ctx context.Context, run *Run, rawTap io.Writer) (io.ReadCloser, error) {
	if !run.Restorable() {
		return nil, ErrNotRestorable
	}
	job, err := s.jobOfRun(ctx, run)
	if err != nil {
		return nil, err
	}
	src, err := s.openRunArchive(ctx, run, job)
	if err != nil {
		return nil, err
	}
	if rawTap != nil {
		src = &tappedReader{Reader: io.TeeReader(src, rawTap), Closer: src}
	}
	if !run.Encrypted {
		return src, nil
	}
	dec, err := wrapDecrypt(src, s.secrets)
	if err != nil {
		_ = src.Close()
		return nil, err
	}
	// Closing the decrypting reader closes src.
	return dec, nil
}

// jobOfRun returns the run's job, deleted ones included, or nil when the
// job row no longer exists.
func (s *Service) jobOfRun(ctx context.Context, run *Run) (*Job, error) {
	job, err := s.store.getJobForRun(ctx, run.JobID)
	if errors.Is(err, ErrJobNotFound) {
		return nil, nil
	}
	return job, err
}

type tappedReader struct {
	io.Reader
	io.Closer
}

func buildTarget(typ string, cfg any) (targets.Target, error) {
	switch typ {
	case "local":
		return targets.NewLocal(cfg)
	case "s3":
		return targets.NewS3(cfg)
	case "sftp":
		return targets.NewSFTP(cfg)
	case "smb":
		return targets.NewSMB(cfg)
	case "webdav":
		return targets.NewWebDAV(cfg)
	}
	return nil, ErrUnknownTargetType
}

func validateJob(in JobInput) error {
	if in.Name == "" {
		return errors.New("name required")
	}
	if in.TargetID == 0 && in.TargetType == "" {
		return errors.New("target_id or target_type required")
	}
	if len(in.Sources) == 0 {
		return errors.New("at least one source required")
	}
	if len(in.Sources) > 1 {
		// The executor handles exactly one source; operators who need to
		// back up several things create one job per source.
		return errors.New("exactly one source per job — create one job per stack/volume/system you want to back up")
	}
	for _, src := range in.Sources {
		if src.Type == "volume" {
			if err := docker.CheckVolumeName(src.Name); err != nil {
				return fmt.Errorf("volume source must be a Docker volume name, not a path: %w", err)
			}
		}
	}
	if err := validateClusterJob(in); err != nil {
		return err
	}
	if in.Schedule != "" {
		if _, err := cronsched.Parse(in.Schedule); err != nil {
			return err
		}
	}
	return nil
}

// ErrJobKindChanged refuses moving a job between a host and a cluster, or
// to another cluster: its runs were taken where it ran before.
var ErrJobKindChanged = errors.New("a backup job can't move between a host and a cluster or to another cluster; create a new job instead")

// ErrStopServicesKind refuses the stop option outside cluster stack jobs:
// it scales the stack's Swarm services.
var ErrStopServicesKind = errors.New("stop_services only applies to cluster jobs that back up a stack")

// StopServicesApplies reports whether in is a job the stop option can be
// set on: a cluster job with a stack source.
func StopServicesApplies(in JobInput) bool {
	return in.ClusterID != "" && len(in.Sources) == 1 && in.Sources[0].Type == "stack"
}

var (
	ErrHookServiceOnHost  = errors.New("a hook names a service only on cluster jobs; on a host it names a container")
	ErrClusterHookService = errors.New("a hook of a cluster job names a Swarm service, not a container")
)

// validateClusterJob applies the rules of cluster jobs: no host, no system
// source, hooks that name a service, and shared volumes only there.
func validateClusterJob(in JobInput) error {
	hooks := append(slices.Clone(in.PreHooks), in.PostHooks...)
	if in.ClusterID == "" {
		if len(in.SharedVolumes) > 0 {
			return errors.New("shared_volumes only applies to cluster jobs")
		}
		if in.StopServices {
			return ErrStopServicesKind
		}
		for _, h := range hooks {
			if h.Service != "" {
				return ErrHookServiceOnHost
			}
		}
		return nil
	}
	if in.HostID != "" {
		return errors.New("a cluster job has no host_id")
	}
	if HasSystemSource(in.Sources) {
		return errors.New("system backups run on the server host only")
	}
	if in.StopServices && !StopServicesApplies(in) {
		return ErrStopServicesKind
	}
	for _, h := range hooks {
		if h.Container != "" || !agents.ValidObjectName(h.Service) {
			return ErrClusterHookService
		}
		if len(h.Cmd) == 0 {
			return errors.New("hook command required")
		}
	}
	for _, v := range in.SharedVolumes {
		if err := docker.CheckVolumeName(v); err != nil {
			return fmt.Errorf("shared volume %q: %w", v, err)
		}
	}
	return nil
}
