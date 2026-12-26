package backup

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/i18n"
	"github.com/dockmesh/dockmesh/internal/notices"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

// Volumes that Dockmesh's own containers mount hold the database, keys and
// certificates. Only jobs an admin saved read them, and the archives stay
// with admins.

// ErrOwnVolumeJob ends a run that would read one of Dockmesh's own volumes
// for a job no admin saved.
var ErrOwnVolumeJob = errors.New("this job backs up a volume that Dockmesh itself uses, which only an admin may set up; an admin can open the job and save it to allow it")

// ErrOwnVolumeHook refuses a hook of a job no admin saved.
var ErrOwnVolumeHook = errors.New("the hook runs in a container that mounts a volume Dockmesh itself uses, which only an admin may set up; an admin can open the job and save it to allow it")

// ownVolumeLister is implemented by host resolvers that can tell which
// volumes of a host are Dockmesh's own.
type ownVolumeLister interface {
	OwnVolumes(ctx context.Context, hostID string) (host.OwnVolumes, error)
}

func (r *registryResolver) OwnVolumes(ctx context.Context, hostID string) (host.OwnVolumes, error) {
	h, err := r.reg.Pick(hostID)
	if err != nil {
		return host.OwnVolumes{}, err
	}
	return host.ListOwnVolumes(ctx, h)
}

// SetAdminCheck wires in whether a user is an admin now. It decides about
// jobs last saved before Dockmesh recorded whether an admin did.
func (s *Service) SetAdminCheck(isAdmin func(userID string) bool) { s.exec.isAdmin.Store(&isAdmin) }

func (e *Executor) ownVolumes(ctx context.Context, hostID string) (host.OwnVolumes, error) {
	l, ok := e.hosts.(ownVolumeLister)
	if !ok {
		return host.OwnVolumes{}, errors.New("no host registry to list containers with")
	}
	return l.OwnVolumes(ctx, defaultStr(hostID, "local"))
}

// ownVolumeSets lists the containers of each host once.
type ownVolumeSets struct {
	e    *Executor
	sets map[string]host.OwnVolumes
}

func (s ownVolumeSets) on(ctx context.Context, hostID string) (host.OwnVolumes, error) {
	if set, ok := s.sets[hostID]; ok {
		return set, nil
	}
	set, err := s.e.ownVolumes(ctx, hostID)
	if err == nil {
		s.sets[hostID] = set
	}
	return set, err
}

// ownProject stands for a compose project of Dockmesh's own containers in
// the list of what an admin approved; no volume can have that name.
const ownProject = "@project"

// ownVolumesOf returns Dockmesh's own volumes that a job an admin saves
// reads, nil when nobody approves them or they can't be told now. The
// first run records them then.
func (s *Service) ownVolumesOf(ctx context.Context, in JobInput) *[]string {
	if in.SavedByAdmin == nil || !*in.SavedByAdmin || in.ClusterID != "" || HasSystemSource(in.Sources) {
		return nil
	}
	set, err := s.exec.ownVolumes(ctx, in.HostID)
	if err != nil {
		return nil
	}
	own := []string{}
	for _, src := range in.Sources {
		names := []string{src.Name}
		if src.Type == "stack" {
			if set.Project(src.Name) {
				own = append(own, ownProject)
			}
			if names, err = s.StackVolumes(ctx, src.Name); err != nil {
				return nil
			}
		}
		for _, name := range names {
			if set.Has(name) {
				own = append(own, name)
			}
		}
	}
	return &own
}

// JobHoldsOwnVolumes reports whether an admin approved reading Dockmesh's
// own volumes for the job or a kept run of it holds one, also while its
// stack doesn't name them.
func (s *Service) JobHoldsOwnVolumes(ctx context.Context, j *Job) (bool, error) {
	if j.approvedOwn != nil && len(*j.approvedOwn) > 0 {
		return true, nil
	}
	return s.store.keptRunHoldsOwn(ctx, "job_id", j.ID)
}

// ownVolumeGuard decides for one run which volumes it may read.
type ownVolumeGuard struct {
	ownVolumeSets
	job   *Job
	runID int64
	// holds is set once the run reads one of Dockmesh's own volumes, and
	// own lists those it read.
	holds bool
	own   []string
}

func (e *Executor) newOwnVolumeGuard(job *Job, runID int64) *ownVolumeGuard {
	return &ownVolumeGuard{ownVolumeSets: ownVolumeSets{e, map[string]host.OwnVolumes{}}, job: job, runID: runID}
}

func (g *ownVolumeGuard) check(ctx context.Context, plan *ClusterPlan) error {
	if plan != nil {
		return g.checkPlan(ctx, plan)
	}
	return g.checkSource(ctx)
}

// checkVolume refuses volume name on hostID unless it is an ordinary one
// or an admin saved the job. A host whose containers can't be listed
// counts as one where every volume is Dockmesh's own.
func (g *ownVolumeGuard) checkVolume(ctx context.Context, hostID, name string) error {
	set, err := g.on(ctx, hostID)
	if err == nil && !set.Has(name) {
		return nil
	}
	return g.admit(ctx, name, err)
}

// checkSource is checkVolume for the job's source, before any hook runs.
// The volumes of a stack are checked when they are read.
func (g *ownVolumeGuard) checkSource(ctx context.Context) error {
	for _, src := range g.job.Sources {
		switch src.Type {
		case "volume":
			if err := g.checkVolume(ctx, g.job.HostID, src.Name); err != nil {
				return err
			}
		case "stack":
			set, err := g.on(ctx, g.job.HostID)
			if err == nil && !set.Project(src.Name) {
				continue
			}
			if err := g.admit(ctx, ownProject, err); err != nil {
				return err
			}
		}
	}
	return nil
}

func (g *ownVolumeGuard) checkPlan(ctx context.Context, plan *ClusterPlan) error {
	for _, pv := range plan.Volumes {
		for _, c := range pv.Copies {
			if err := g.checkVolume(ctx, c.HostID, pv.Name); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkHook refuses a hook in a container that mounts one of Dockmesh's own
// volumes unless an admin saved the job. The host's containers are listed
// again for each hook.
func (g *ownVolumeGuard) checkHook(ctx context.Context, target hostBackupTarget, h Hook) error {
	hostID := g.job.HostID
	if c, ok := target.(clusterHookHost); ok {
		hostID = c.hostIDs[h.Container]
	}
	set, listErr := g.e.ownVolumes(ctx, hostID)
	if listErr == nil {
		id, own := set.Container(h.Container)
		if id != "" && len(own) == 0 {
			return nil
		}
		// Docker finds a container by more spellings than its name and ID.
		if id == "" {
			listErr = errors.New("no container has that name or ID")
		}
	}
	byAdmin, err := g.e.savedByAdmin(ctx, g.job)
	switch {
	case err != nil:
		return fmt.Errorf("check who saved the job: %w", err)
	case byAdmin:
		return nil
	case listErr != nil:
		return fmt.Errorf("can't check whether container %s mounts one of Dockmesh's own volumes: %w", h.Container, listErr)
	}
	g.e.raiseOwnVolumeNotice(ctx, g.job)
	return fmt.Errorf("container %s: %w", h.Container, ErrOwnVolumeHook)
}

// admit lets a job go on that an admin saved while it read name already,
// and marks the run, so its archive stays with admins. listErr is why the
// host's containers can't be listed.
func (g *ownVolumeGuard) admit(ctx context.Context, name string, listErr error) error {
	byAdmin, err := g.e.savedByAdmin(ctx, g.job)
	if err != nil {
		return fmt.Errorf("check who saved the job: %w", err)
	}
	if !byAdmin {
		if listErr != nil {
			return fmt.Errorf("can't check whether the job reads one of Dockmesh's own volumes: %w", listErr)
		}
		g.e.raiseOwnVolumeNotice(ctx, g.job)
		return ErrOwnVolumeJob
	}
	if listErr == nil {
		named := slices.ContainsFunc(g.job.Sources, func(s Source) bool { return s.Type == "volume" && s.Name == name })
		if approved := g.job.approvedOwn; approved != nil && !named && !slices.Contains(*approved, name) {
			g.e.raiseOwnVolumeNotice(ctx, g.job)
			return ErrOwnVolumeJob
		}
		g.own = append(g.own, name)
	}
	if g.holds {
		return nil
	}
	if err := g.e.store.setRunOwnVolumes(ctx, g.runID, g.job.Sources, true); err != nil {
		return fmt.Errorf("record that the run holds Dockmesh's own data: %w", err)
	}
	g.holds = true
	return nil
}

// recheck ends the run's approval if it was revoked after the job was read:
// the target may be the one someone else set since.
func (g *ownVolumeGuard) recheck(ctx context.Context) error {
	stored, err := g.e.store.getJob(ctx, g.job.ID)
	if err != nil && !errors.Is(err, ErrJobNotFound) {
		return err
	}
	if err == nil && (stored.savedByAdmin == nil || *stored.savedByAdmin) {
		return nil
	}
	no := false
	g.job.savedByAdmin, g.job.approvedOwn = &no, nil
	if !g.holds {
		return nil
	}
	if err == nil {
		g.e.raiseOwnVolumeNotice(ctx, g.job)
	}
	return ErrOwnVolumeJob
}

// finish records what a completed run showed: the own volumes an admin's
// job reads, if that wasn't known at the save, and that the archive holds
// none. Without the latter the archive is checked when it is opened.
func (g *ownVolumeGuard) finish(ctx context.Context) {
	if g.job.savedByAdmin != nil && *g.job.savedByAdmin && g.job.approvedOwn == nil && g.job.ClusterID == "" {
		approved := append([]string{}, g.own...)
		if err := g.e.store.approveJob(ctx, g.job, &approved); err != nil {
			slog.Warn("backup record the own volumes of a job", "job", g.job.Name, "err", err)
		}
	}
	if !g.holds {
		if err := g.e.store.setRunOwnVolumes(ctx, g.runID, g.job.Sources, false); err != nil {
			slog.Warn("backup record run volumes", "run", g.runID, "err", err)
		}
	}
	resolveOwnVolumeNotice(ctx, g.e.notices, g.job.ID)
}

// guardedVolumes checks each volume before it is read.
type guardedVolumes struct {
	hostBackupTarget
	guard  *ownVolumeGuard
	hostID string
}

func (v guardedVolumes) VolumeTar(ctx context.Context, name string) (io.ReadCloser, error) {
	if err := v.guard.checkVolume(ctx, v.hostID, name); err != nil {
		return nil, err
	}
	return v.hostBackupTarget.VolumeTar(ctx, name)
}

// savedByAdmin reports whether an admin set up the job as it is. For a job
// last saved before this was recorded, the audit log decides: everyone who
// created or changed it under its name or changed its target has to be an
// admin, and none of it was done with an API token, whose rights can be
// narrower than its owner's.
func (e *Executor) savedByAdmin(ctx context.Context, job *Job) (bool, error) {
	if job.savedByAdmin != nil {
		return *job.savedByAdmin, nil
	}
	isAdmin := e.isAdmin.Load()
	if isAdmin == nil {
		return false, errors.New("the server is still starting")
	}
	users, err := e.store.jobAuthors(ctx, job)
	if err != nil {
		return false, err
	}
	for _, id := range users {
		if !(*isAdmin)(id) {
			return false, nil
		}
	}
	if len(users) == 0 {
		return false, nil
	}
	// Kept, so the answer outlives the audit entries and the account.
	if err := e.store.approveJob(ctx, job, nil); err != nil {
		slog.Warn("backup record who saved a job", "job", job.Name, "err", err)
	}
	return true, nil
}

// jobAuthors returns the users the audit log names for creating or
// changing the job under its current name or changing its target, "" for an
// API token.
func (s *store) jobAuthors(ctx context.Context, job *Job) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT ts, COALESCE(user_id, ''), COALESCE(details, '') FROM audit_log
		WHERE action IN (?, ?) AND target = ? OR action = ? AND target = ?`,
		audit.ActionBackupJobCreate, audit.ActionBackupJobUpdate, "backup:"+job.Name,
		audit.ActionBackupTargetUpdate, fmt.Sprintf("backup-target:%d", job.TargetID))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var ts any
		var id, details string
		if err := rows.Scan(&ts, &id, &details); err != nil {
			return nil, err
		}
		// Entries from before the job was created are about another job
		// that had its name.
		if at, ok := ts.(time.Time); ok && at.Before(job.CreatedAt) {
			continue
		}
		if strings.Contains(details, `"api_token_id"`) {
			id = ""
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func ownVolumeNoticeKey(jobID int64) string { return fmt.Sprintf("backups.own-volume-job.%d", jobID) }

func (e *Executor) raiseOwnVolumeNotice(ctx context.Context, job *Job) {
	if e.notices == nil {
		return
	}
	if err := e.notices.Raise(context.WithoutCancel(ctx), notices.RaiseInput{
		Key:      ownVolumeNoticeKey(job.ID),
		Audience: notices.Admins(),
		Severity: notices.SevWarning,
		Title:    i18n.Msg("notice.backup_own_volume.title", job.Name),
		Body:     i18n.Msg("notice.backup_own_volume.body"),
		Link:     "/backups",
	}); err != nil {
		slog.Warn("backup own volume notice", "job", job.Name, "err", err)
	}
}

func resolveOwnVolumeNotice(ctx context.Context, n *notices.Service, jobID int64) {
	if n == nil {
		return
	}
	if err := n.Resolve(ctx, ownVolumeNoticeKey(jobID)); err != nil {
		slog.Warn("backup own volume notice", "job", jobID, "err", err)
	}
}

// RunHoldsOwnVolumes reports whether the run's archive holds one of
// Dockmesh's own volumes. Runs from before this was recorded are compared
// with what Dockmesh's containers on the run's host mount now; an error
// means that can't be told.
func (s *Service) RunHoldsOwnVolumes(ctx context.Context, run *Run) (bool, error) {
	if run.ownVolumes != nil {
		return *run.ownVolumes, nil
	}
	if run.Status == StatusRunning {
		return false, errors.New("the run has not finished")
	}
	if !run.Restorable() || len(run.Sources) != 1 {
		return false, nil
	}
	job, err := s.jobOfRun(ctx, run)
	if err != nil {
		return false, err
	}
	hostID := run.HostID
	if hostID == "" && job != nil {
		hostID = job.HostID
	}
	sets := ownVolumeSets{s.exec, map[string]host.OwnVolumes{}}
	type copyOn struct{ hostID, volume string }
	var copies []copyOn
	src := run.Sources[0]
	switch {
	case run.ClusterID != "":
		list, err := s.store.runCopies(ctx, run.ID)
		if err != nil {
			return false, err
		}
		for _, c := range list {
			copies = append(copies, copyOn{c.HostID, c.Volume})
		}
	case src.Type == "volume":
		copies = append(copies, copyOn{hostID, src.Name})
	case src.Type == "stack":
		set, err := sets.on(ctx, hostID)
		if err != nil {
			return false, err
		}
		if set.Project(src.Name) {
			return true, nil
		}
		names, err := s.archivedVolumes(ctx, run)
		if err != nil {
			return false, err
		}
		for _, n := range names {
			copies = append(copies, copyOn{hostID, n})
		}
	}
	for _, c := range copies {
		set, err := sets.on(ctx, c.hostID)
		if err != nil {
			return false, err
		}
		if !set.Has(c.volume) {
			continue
		}
		// Only a yes is kept: Dockmesh may have used other volumes when the
		// archive was made.
		if err := s.store.setRunOwnVolumes(ctx, run.ID, run.Sources, true); err != nil {
			slog.Warn("backup record run volumes", "run", run.ID, "err", err)
		}
		return true, nil
	}
	return false, nil
}

// StackVolumes returns the Docker names of the volumes a backup of the
// stack reads.
func (s *Service) StackVolumes(ctx context.Context, stack string) ([]string, error) {
	if s.stacks == nil {
		return nil, stacks.ErrNotFound
	}
	dir, err := s.stacks.Dir(stack)
	if err != nil {
		return nil, err
	}
	env, err := s.exec.stackEnv(ctx, dir, stack)
	if err != nil {
		return nil, err
	}
	return stackVolumeNames(ctx, dir, stack, env)
}

// archivedVolumes reads the volumes a stack archive lists in its manifest,
// which is its first entry.
func (s *Service) archivedVolumes(ctx context.Context, run *Run) ([]string, error) {
	rc, err := s.openRun(ctx, run, nil)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	gz, err := gzip.NewReader(rc)
	if err != nil {
		return nil, err
	}
	tr := tar.NewReader(gz)
	hdr, err := tr.Next()
	if err != nil {
		return nil, err
	}
	if hdr.Name != stackManifestName {
		return nil, errors.New("the archive doesn't list its volumes")
	}
	var m stackManifest
	if err := json.NewDecoder(io.LimitReader(tr, 1<<20)).Decode(&m); err != nil {
		return nil, fmt.Errorf("read the archive's volume list: %w", err)
	}
	return m.Volumes, nil
}
