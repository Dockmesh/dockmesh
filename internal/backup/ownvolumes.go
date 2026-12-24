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

// ownVolumeGuard decides for one run which volumes it may read. Each
// host's containers are listed once.
type ownVolumeGuard struct {
	e     *Executor
	job   *Job
	runID int64
	sets  map[string]host.OwnVolumes
	// holds is set once the run reads one of Dockmesh's own volumes.
	holds bool
}

func (e *Executor) newOwnVolumeGuard(job *Job, runID int64) *ownVolumeGuard {
	return &ownVolumeGuard{e: e, job: job, runID: runID, sets: map[string]host.OwnVolumes{}}
}

func (g *ownVolumeGuard) on(ctx context.Context, hostID string) (host.OwnVolumes, error) {
	if set, ok := g.sets[hostID]; ok {
		return set, nil
	}
	set, err := g.e.ownVolumes(ctx, hostID)
	if err == nil {
		g.sets[hostID] = set
	}
	return set, err
}

// checkVolume refuses volume name on hostID unless it is an ordinary one
// or an admin saved the job. A host whose containers can't be listed
// counts as one where every volume is Dockmesh's own.
func (g *ownVolumeGuard) checkVolume(ctx context.Context, hostID, name string) error {
	set, err := g.on(ctx, hostID)
	if err == nil && !set.Has(name) {
		return nil
	}
	return g.admit(ctx, err)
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
			if err := g.admit(ctx, err); err != nil {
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

// admit lets a job an admin saved go on and marks the run, so its archive
// stays with admins. listErr is why the host's containers can't be listed.
func (g *ownVolumeGuard) admit(ctx context.Context, listErr error) error {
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
	if g.holds {
		return nil
	}
	if err := g.e.store.setRunOwnVolumes(ctx, g.runID, g.job.Sources, true); err != nil {
		return fmt.Errorf("record that the run holds Dockmesh's own data: %w", err)
	}
	g.holds = true
	return nil
}

// finish records that a completed archive holds none of Dockmesh's own
// volumes. Without the record the archive is checked when it is opened.
func (g *ownVolumeGuard) finish(ctx context.Context) {
	if !g.holds {
		if err := g.e.store.setRunOwnVolumes(ctx, g.runID, g.job.Sources, false); err != nil {
			slog.Warn("backup record run volumes", "run", g.runID, "err", err)
		}
	}
	resolveOwnVolumeNotice(ctx, g.e.notices, g.job.ID)
}

// guardedVolumes checks each volume before it is read from src.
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
// created or changed it under its name has to be an admin.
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
	if err := e.store.setJobSavedByAdmin(ctx, job); err != nil {
		slog.Warn("backup record who saved a job", "job", job.Name, "err", err)
	}
	return true, nil
}

// jobAuthors returns the users the audit log names for creating or
// changing the job under its current name.
func (s *store) jobAuthors(ctx context.Context, job *Job) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT ts, COALESCE(user_id, '') FROM audit_log WHERE action IN (?, ?) AND target = ?`,
		audit.ActionBackupJobCreate, audit.ActionBackupJobUpdate, "backup:"+job.Name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var ts any
		var id string
		if err := rows.Scan(&ts, &id); err != nil {
			return nil, err
		}
		// Entries from before the job was created are about another job
		// that had its name.
		if at, ok := ts.(time.Time); ok && at.Before(job.CreatedAt) {
			continue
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
		set, err := s.exec.ownVolumes(ctx, hostID)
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
	own := false
	sets := map[string]host.OwnVolumes{}
	for _, c := range copies {
		set, ok := sets[c.hostID]
		if !ok {
			if set, err = s.exec.ownVolumes(ctx, c.hostID); err != nil {
				return false, err
			}
			sets[c.hostID] = set
		}
		own = own || set.Has(c.volume)
	}
	if err := s.store.setRunOwnVolumes(ctx, run.ID, run.Sources, own); err != nil {
		slog.Warn("backup record run volumes", "run", run.ID, "err", err)
	}
	return own, nil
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
