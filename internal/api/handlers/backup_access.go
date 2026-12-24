package handlers

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"

	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/backup"
	"github.com/dockmesh/dockmesh/internal/rbac"
)

// callerIsAdmin reports whether the caller may change instance settings,
// which only an assignment on everything grants. Material that unlocks the
// whole install (system archives) is restricted to such callers.
func (h *Handlers) callerIsAdmin(r *http.Request) bool {
	return middleware.AccessOf(r.Context()).AllowsGlobally(rbac.PermSystemUpdate)
}

// requireJobAccess guards every write to a backup job. A
// system source puts the whole install (database, secrets, backup key)
// into the archive and wherever its target points, so such jobs are
// admin-only; any other job needs its host, before and after the change,
// in the caller's scope. prev is nil on create, next is nil when the job
// itself is not being rewritten.
func (h *Handlers) requireJobAccess(w http.ResponseWriter, r *http.Request, prev *backup.Job, next *backup.JobInput) bool {
	system := (prev != nil && backup.HasSystemSource(prev.Sources)) || (next != nil && backup.HasSystemSource(next.Sources))
	if system {
		if h.callerIsAdmin(r) {
			return true
		}
		h.denyPerm(w, r, rbac.PermSystemUpdate, "only an admin can manage or run system backup jobs")
		return false
	}
	var hosts []string
	if prev != nil {
		if prev.ClusterID != "" {
			if !h.requireClusterJobScope(w, r, prev.ClusterID, prev.Sources) {
				return false
			}
		} else {
			hosts = append(hosts, prev.HostID)
		}
	}
	if next != nil {
		if next.ClusterID != "" {
			if !h.requireClusterJobScope(w, r, next.ClusterID, next.Sources) {
				return false
			}
		} else {
			hosts = append(hosts, next.HostID)
		}
	}
	for _, hostID := range hosts {
		if hostID == "" {
			hostID = "local"
		}
		if !h.requireHostAccess(w, r, hostID) {
			return false
		}
		scopeReq := h.hostScopeReq(hostID)
		if !h.allowedOn(r, scopeReq) {
			h.writeScopeDenied(w, r, rbac.PermBackupsUpdate, scopeReq, "")
			return false
		}
	}
	return true
}

// requireTargetAccess guards writes to a saved target (its settings, its
// accepted host key): they change where every job using it writes, so the
// caller needs requireJobAccess for each of those jobs, deleted ones
// included. A target with a system job or the audit archive is admin-only.
func (h *Handlers) requireTargetAccess(w http.ResponseWriter, r *http.Request, targetID int64) bool {
	if !h.requireNotAuditTarget(w, r, targetID) {
		return false
	}
	if h.Backups == nil {
		return true
	}
	jobs, err := h.Backups.JobsUsingTarget(r.Context(), targetID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return false
	}
	own := h.newOwnVolumeCheck()
	for i := range jobs {
		if !h.requireJobAccess(w, r, &jobs[i], nil) || !h.requireJobNotOwn(w, r, own, &jobs[i]) {
			return false
		}
	}
	if h.callerIsAdmin(r) {
		return true
	}
	held, err := h.Backups.TargetHoldsOwnVolumes(r.Context(), targetID)
	return h.allowOwnVolume(w, r, held, err)
}

// isAuditTarget reports whether the audit log is archived to targetID.
func (h *Handlers) isAuditTarget(targetID int64) bool {
	return targetID > 0 && h.AuditRetention != nil && h.AuditRetention.Config().TargetID == targetID
}

// requireNotAuditTarget keeps the audit archive target to admins: its
// settings say where the tamper-evidence log goes.
func (h *Handlers) requireNotAuditTarget(w http.ResponseWriter, r *http.Request, targetID int64) bool {
	if !h.isAuditTarget(targetID) || h.callerIsAdmin(r) {
		return true
	}
	h.denyPerm(w, r, rbac.PermSystemUpdate, "only an admin can use or change the target the audit log is archived to")
	return false
}

// requireRunAccess guards everything that reads or restores a run's
// archive or log: system runs need an admin, all others the host the run
// was taken on in the caller's scope. A run whose job is gone is
// admin-only.
func (h *Handlers) requireRunAccess(w http.ResponseWriter, r *http.Request, run *backup.Run, perm rbac.Perm) bool {
	if backup.HasSystemSource(run.Sources) {
		if h.callerIsAdmin(r) {
			return true
		}
		h.denyPerm(w, r, rbac.PermSystemUpdate, "only an admin can access system backups")
		return false
	}
	job, err := h.Backups.GetJob(r.Context(), run.JobID)
	if errors.Is(err, backup.ErrJobNotFound) {
		if h.callerIsAdmin(r) {
			return true
		}
		h.denyPerm(w, r, rbac.PermSystemUpdate, "only an admin can access runs of a deleted job")
		return false
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return false
	}
	if run.ClusterID != "" {
		return h.requireClusterJobScope(w, r, run.ClusterID, run.Sources)
	}
	hostID := backup.RunHostOf(run, job)
	if !h.requireHostAccess(w, r, hostID) {
		return false
	}
	scopeReq := h.hostScopeReq(hostID)
	if !h.allowedOn(r, scopeReq) {
		h.writeScopeDenied(w, r, perm, scopeReq, "")
		return false
	}
	return true
}

// backupRunVisible applies backupJobVisible to the host and sources the
// run was taken with. System runs and runs of a deleted job are
// admin-only, like their archives. jobs holds the current jobs by id.
func (h *Handlers) backupRunVisible(r *http.Request, run *backup.Run, jobs map[int64]backup.Job) bool {
	if backup.HasSystemSource(run.Sources) {
		return h.callerIsAdmin(r)
	}
	job, ok := jobs[run.JobID]
	if !ok {
		return h.callerIsAdmin(r)
	}
	job.HostID, job.ClusterID = backup.RunHostOf(run, &job), run.ClusterID
	job.Sources = run.Sources
	return h.backupJobVisible(r, job)
}

func (h *Handlers) backupJobsByID(r *http.Request) (map[int64]backup.Job, error) {
	jobs, err := h.Backups.ListJobs(r.Context())
	if err != nil {
		return nil, err
	}
	out := make(map[int64]backup.Job, len(jobs))
	for _, j := range jobs {
		out[j.ID] = j
	}
	return out, nil
}

// backupTargetVisible hides a saved target whose jobs the caller cannot
// all see: its settings name the share, bucket or server those jobs write
// to. A target no job uses stays visible so it can be picked for a new job,
// unless the audit log is archived to it.
func (h *Handlers) backupTargetVisible(r *http.Request, targetID int64) (bool, error) {
	if h.callerIsAdmin(r) {
		return true, nil
	}
	if h.isAuditTarget(targetID) {
		return false, nil
	}
	if h.Backups == nil {
		return true, nil
	}
	jobs, err := h.Backups.JobsUsingTarget(r.Context(), targetID)
	if err != nil {
		return false, err
	}
	for _, j := range jobs {
		if !h.backupJobVisible(r, j) {
			return false, nil
		}
	}
	return true, nil
}

// runForAccess loads the run named by {id} and applies requireRunAccess.
func (h *Handlers) runForAccess(w http.ResponseWriter, r *http.Request, perm rbac.Perm) (*backup.Run, bool) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return nil, false
	}
	run, err := h.Backups.GetRun(r.Context(), id)
	if errors.Is(err, backup.ErrRunNotFound) {
		writeError(w, http.StatusNotFound, "not found")
		return nil, false
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return nil, false
	}
	if !h.requireRunAccess(w, r, run, perm) {
		return nil, false
	}
	if !h.callerIsAdmin(r) {
		own, err := h.Backups.RunHoldsOwnVolumes(r.Context(), run)
		if perm == rbac.PermBackupsView || perm == rbac.PermBackupsDelete {
			// These don't open the archive, so not being able to look into
			// it refuses nothing.
			err = nil
		}
		if h.writeArchiveMissing(w, r, run, err) || !h.allowOwnVolume(w, r, own, err) {
			return nil, false
		}
	}
	return run, true
}

// requireJobNotOwn is requireSourcesNotOwn for a stored job, which counts
// what an admin approved for it too.
func (h *Handlers) requireJobNotOwn(w http.ResponseWriter, r *http.Request, c *ownVolumeCheck, job *backup.Job) bool {
	if !h.callerIsAdmin(r) {
		if held, err := h.Backups.JobHoldsOwnVolumes(r.Context(), job); held || err != nil {
			return h.allowOwnVolume(w, r, held, err)
		}
	}
	return h.requireSourcesNotOwn(w, r, c, job.HostID, job.ClusterID, job.Sources)
}

// requireSourcesNotOwn keeps jobs that back up Dockmesh's own volumes to
// admins.
func (h *Handlers) requireSourcesNotOwn(w http.ResponseWriter, r *http.Request, c *ownVolumeCheck, hostID, clusterID string, sources []backup.Source) bool {
	if backup.HasSystemSource(sources) || h.callerIsAdmin(r) {
		return true
	}
	own, err := c.anyOwn(r.Context(), hostID, clusterID, sources)
	return h.allowOwnVolume(w, r, own, err)
}

// jobForAccess loads the job named by {id} and applies requireJobAccess.
func (h *Handlers) jobForAccess(w http.ResponseWriter, r *http.Request) (*backup.Job, bool) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return nil, false
	}
	job, err := h.Backups.GetJob(r.Context(), id)
	if errors.Is(err, backup.ErrJobNotFound) {
		writeError(w, http.StatusNotFound, "not found")
		return nil, false
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return nil, false
	}
	if !h.requireJobAccess(w, r, job, nil) {
		return nil, false
	}
	if !h.requireJobNotOwn(w, r, h.newOwnVolumeCheck(), job) {
		return nil, false
	}
	return job, true
}

// clusterJobRes is the resource a cluster job is checked on: the cluster,
// narrowed to the stack for a stack source. A host scope on one of the
// cluster's nodes never covers it.
func clusterJobRes(clusterID string, sources []backup.Source) rbac.Resource {
	res := rbac.Resource{ClusterID: clusterID}
	if len(sources) == 1 && sources[0].Type == "stack" {
		res.StackName = sources[0].Name
	}
	return res
}

// requireClusterJobScope requires the route's permissions on a cluster
// job's resource.
func (h *Handlers) requireClusterJobScope(w http.ResponseWriter, r *http.Request, clusterID string, sources []backup.Source) bool {
	res := clusterJobRes(clusterID, sources)
	if h.allowedOn(r, res) {
		return true
	}
	h.writeScopeDenied(w, r, h.missingOn(r, res), res, "cluster "+clusterID)
	return false
}
