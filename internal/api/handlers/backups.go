package handlers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"

	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/backup"
	"github.com/dockmesh/dockmesh/internal/backup/targets"
	"github.com/dockmesh/dockmesh/internal/docker"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/operations"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/redact"
	"github.com/dockmesh/dockmesh/internal/spool"
	"github.com/dockmesh/dockmesh/internal/stacks"
	"github.com/go-chi/chi/v5"
)

func (h *Handlers) ListBackupJobs(w http.ResponseWriter, r *http.Request) {
	if h.Backups == nil {
		writeError(w, http.StatusServiceUnavailable, "backups not configured")
		return
	}
	jobs, err := h.Backups.ListJobs(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]*backup.Job, 0, len(jobs))
	for i := range jobs {
		if h.backupJobVisible(r, jobs[i]) {
			out = append(out, redactJob(&jobs[i]))
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handlers) GetBackupJob(w http.ResponseWriter, r *http.Request) {
	if h.Backups == nil {
		writeError(w, http.StatusServiceUnavailable, "backups not configured")
		return
	}
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}
	job, err := h.Backups.GetJob(r.Context(), id)
	if errors.Is(err, backup.ErrJobNotFound) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !h.backupJobVisible(r, *job) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	writeJSON(w, http.StatusOK, redactJob(job))
}

func (h *Handlers) CreateBackupJob(w http.ResponseWriter, r *http.Request) {
	if h.Backups == nil {
		writeError(w, http.StatusServiceUnavailable, "backups not configured")
		return
	}
	var in backup.JobInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	if !h.requireNotAuditTarget(w, r, in.TargetID) {
		return
	}
	if err := resolveJobTargetSecrets(&in, nil); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := h.deriveStackJobHost(r, nil, &in); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !h.requireJobAccess(w, r, nil, &in) || !h.checkBackupJobScope(w, r, in) || !h.checkBackupJobPlacement(w, r, nil, in) ||
		!h.checkStopServices(w, r, nil, in) {
		return
	}
	admin := h.callerIsAdmin(r)
	in.SavedByAdmin = &admin
	job, err := h.Backups.CreateJob(r.Context(), in)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	h.syncBackupNameNotice(r)
	var created map[string]any
	if job.ClusterID != "" {
		created = map[string]any{"job_id": job.ID, "cluster_id": job.ClusterID}
		if job.StopServices {
			created["stop_services"] = true
		}
	}
	h.audit(r, audit.ActionBackupJobCreate, "backup:"+job.Name, created)
	writeJSON(w, http.StatusCreated, redactJob(job))
}

func (h *Handlers) UpdateBackupJob(w http.ResponseWriter, r *http.Request) {
	if h.Backups == nil {
		writeError(w, http.StatusServiceUnavailable, "backups not configured")
		return
	}
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}
	var in backup.JobInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	prev, err := h.Backups.GetJob(r.Context(), id)
	if errors.Is(err, backup.ErrJobNotFound) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := h.deriveStackJobHost(r, prev, &in); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !h.requireJobAccess(w, r, prev, &in) || !h.requireJobNotOwn(w, r, h.newOwnVolumeCheck(), prev) ||
		!h.checkBackupJobScope(w, r, in) || !h.checkBackupJobPlacement(w, r, prev, in) || !h.checkStopServices(w, r, prev, in) {
		return
	}
	if in.TargetID != prev.TargetID && !h.requireNotAuditTarget(w, r, in.TargetID) {
		return
	}
	if err := resolveJobTargetSecrets(&in, prev); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	admin := h.callerIsAdmin(r)
	in.SavedByAdmin = &admin
	job, err := h.Backups.UpdateJob(r.Context(), id, in)
	if errors.Is(err, backup.ErrJobNotFound) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if errors.Is(err, backup.ErrJobKindChanged) {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	if errors.Is(err, targets.ErrCredentialsUnreadable) {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	h.syncBackupNameNotice(r)
	var details map[string]any
	if job.TargetID != prev.TargetID {
		details = map[string]any{
			"job_id": job.ID, "target_id": job.TargetID, "previous_target_id": prev.TargetID,
			"runs_at_previous_location": job.RunsAtPreviousLocation,
		}
	}
	if job.ClusterID != "" {
		if details == nil {
			details = map[string]any{"job_id": job.ID}
		}
		details["cluster_id"] = job.ClusterID
		if job.StopServices != prev.StopServices {
			details["stop_services"], details["previous_stop_services"] = job.StopServices, prev.StopServices
		}
	}
	h.audit(r, audit.ActionBackupJobUpdate, "backup:"+job.Name, details)
	writeJSON(w, http.StatusOK, redactJob(job))
}

func (h *Handlers) DeleteBackupJob(w http.ResponseWriter, r *http.Request) {
	if h.Backups == nil {
		writeError(w, http.StatusServiceUnavailable, "backups not configured")
		return
	}
	job, ok := h.jobForAccess(w, r)
	if !ok {
		return
	}
	if err := h.Backups.DeleteJob(r.Context(), job.ID); errors.Is(err, backup.ErrJobNotFound) {
		writeError(w, http.StatusNotFound, "not found")
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	h.syncBackupNameNotice(r)
	h.audit(r, audit.ActionBackupJobDelete, "backup:"+strconv.FormatInt(job.ID, 10), nil)
	w.WriteHeader(http.StatusNoContent)
}

// AcknowledgeBackupJobReview clears the needs_review flag on a backup
// job. Mode is taken from the URL: "keep" preserves the job, "disable"
// also flips enabled=0 so the scheduler stops firing it.
func (h *Handlers) AcknowledgeBackupJobReview(w http.ResponseWriter, r *http.Request) {
	if h.Backups == nil {
		writeError(w, http.StatusServiceUnavailable, "backups not configured")
		return
	}
	mode := chi.URLParam(r, "mode")
	if mode != "keep" && mode != "disable" {
		writeError(w, http.StatusBadRequest, "mode must be 'keep' or 'disable'")
		return
	}
	job, ok := h.jobForAccess(w, r)
	if !ok {
		return
	}
	if err := h.Backups.AcknowledgeReview(r.Context(), job.ID, mode); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	h.audit(r, audit.ActionBackupJobUpdate, "backup:"+strconv.FormatInt(job.ID, 10), map[string]string{"review": mode})
	w.WriteHeader(http.StatusNoContent)
}

// AcceptBackupHostKey trusts the changed SFTP host key a job last saw.
//
//	POST /api/v1/backups/jobs/{id}/accept-host-key
func (h *Handlers) AcceptBackupHostKey(w http.ResponseWriter, r *http.Request) {
	if h.Backups == nil {
		writeError(w, http.StatusServiceUnavailable, "backups not configured")
		return
	}
	job, ok := h.jobForAccess(w, r)
	if !ok {
		return
	}
	if job.TargetID > 0 && !h.requireTargetAccess(w, r, job.TargetID) {
		return
	}
	id := job.ID
	if job.TargetID > 0 {
		if !h.revokeApprovals(w, r, job.TargetID) {
			return
		}
	} else if !h.callerIsAdmin(r) {
		if err := h.Backups.RevokeJobApproval(r.Context(), id); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	err := h.Backups.AcceptHostKey(r.Context(), id)
	switch {
	case errors.Is(err, backup.ErrJobNotFound):
		writeError(w, http.StatusNotFound, "not found")
		return
	case errors.Is(err, backup.ErrNoPendingHostKey):
		writeError(w, http.StatusConflict, err.Error())
		return
	case err != nil:
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	h.audit(r, "backup.accept_host_key", "backup-job:"+strconv.FormatInt(id, 10), nil)
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handlers) RunBackupJob(w http.ResponseWriter, r *http.Request) {
	if h.Backups == nil {
		writeError(w, http.StatusServiceUnavailable, "backups not configured")
		return
	}
	job, ok := h.jobForAccess(w, r)
	if !ok {
		return
	}
	// A run of a job with the stop option takes the stack's services
	// down, so whoever starts it needs what scaling them needs.
	if job.StopServices {
		if res := clusterJobRes(job.ClusterID, job.Sources); !h.allowedOn(r, res, rbac.PermStacksDeploy) {
			h.writeScopeDenied(w, r, rbac.PermStacksDeploy, res, "stack "+res.StackName)
			return
		}
	}
	run, err := h.Backups.StartRun(operations.WithActor(r.Context(), opActor(r.Context())), job.ID)
	switch {
	case errors.Is(err, backup.ErrJobNotFound):
		writeError(w, http.StatusNotFound, "not found")
		return
	case errors.Is(err, backup.ErrJobRunning):
		writeError(w, http.StatusConflict, err.Error())
		return
	case err != nil:
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	details := map[string]any{"job": job.Name, "run_id": run.ID}
	if job.ClusterID != "" {
		details["cluster_id"] = job.ClusterID
	}
	h.audit(r, audit.ActionBackupRun, "backup-job:"+strconv.FormatInt(job.ID, 10), details)
	writeJSON(w, http.StatusAccepted, run)
}

// GetBackupSchedule reports the time zone backup schedules run in.
func (h *Handlers) GetBackupSchedule(w http.ResponseWriter, r *http.Request) {
	if h.Backups == nil {
		writeError(w, http.StatusServiceUnavailable, "backups not configured")
		return
	}
	writeJSON(w, http.StatusOK, h.Backups.ScheduleInfo())
}

func (h *Handlers) ListBackupRuns(w http.ResponseWriter, r *http.Request) {
	if h.Backups == nil {
		writeError(w, http.StatusServiceUnavailable, "backups not configured")
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 {
		limit = 100
	}
	runs, err := h.Backups.ListRuns(r.Context(), limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	jobs, err := h.backupJobsByID(r)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]backup.Run, 0, len(runs))
	for i := range runs {
		if h.backupRunVisible(r, &runs[i], jobs) {
			// The reason names the target's server and path; only the run
			// itself shows it, to callers who may see that target.
			runs[i].ArchiveMissingReason = ""
			out = append(out, runs[i])
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// GetBackupRun returns a single run row. The run-detail drawer in the
// UI polls this while a manual run is in flight; the list endpoint
// would force the frontend to filter client-side and miss status
// transitions for runs that aged out of the limit window.
func (h *Handlers) GetBackupRun(w http.ResponseWriter, r *http.Request) {
	if h.Backups == nil {
		writeError(w, http.StatusServiceUnavailable, "backups not configured")
		return
	}
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}
	run, err := h.Backups.GetRun(r.Context(), id)
	if errors.Is(err, backup.ErrRunNotFound) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	jobs := map[int64]backup.Job{}
	if job, err := h.Backups.GetJob(r.Context(), run.JobID); err == nil {
		jobs[job.ID] = *job
	} else if !errors.Is(err, backup.ErrJobNotFound) {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !h.backupRunVisible(r, run, jobs) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if run.ArchiveMissingAt != nil && !h.runTargetsVisible(r, run) {
		run.ArchiveMissingReason = hiddenArchiveReason(run.ID)
	}
	writeJSON(w, http.StatusOK, run)
}

// DeleteBackupRun removes a run whose archive was found missing from the
// list. Runs with an archive are only removed by retention, so nothing
// that can still be restored disappears.
//
//	DELETE /api/v1/backups/runs/{id}
func (h *Handlers) DeleteBackupRun(w http.ResponseWriter, r *http.Request) {
	if h.Backups == nil {
		writeError(w, http.StatusServiceUnavailable, "backups not configured")
		return
	}
	run, ok := h.runForAccess(w, r, rbac.PermBackupsDelete)
	if !ok {
		return
	}
	err := h.Backups.RemoveMissingRun(r.Context(), run.ID)
	if errors.Is(err, backup.ErrArchivePresent) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error(), "code": "archive_present"})
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	h.audit(r, audit.ActionBackupRunRemove, "backup-run:"+strconv.FormatInt(run.ID, 10), map[string]any{
		"job_id": run.JobID, "job_name": run.JobName, "archive_missing_at": run.ArchiveMissingAt,
	})
	w.WriteHeader(http.StatusNoContent)
}

// GetBackupRunLog returns the captured log lines for one run, in
// chronological order. Includes info/warn/error narration emitted by
// the executor at phase boundaries plus verbatim hook stdout/stderr
// (capped at 16 KB per hook so noisy hooks can't blow the table).
// Hook output can carry secrets, so the log is guarded like the archive.
//
//	GET /api/v1/backups/runs/{id}/log
func (h *Handlers) GetBackupRunLog(w http.ResponseWriter, r *http.Request) {
	if h.Backups == nil {
		writeError(w, http.StatusServiceUnavailable, "backups not configured")
		return
	}
	run, ok := h.runForAccess(w, r, rbac.PermBackupsView)
	if !ok {
		return
	}
	entries, err := h.Backups.RunLog(r.Context(), run.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, entries)
}

// DownloadBackupArchive streams the run's archive bytes to the
// caller. The Service handles transparent decryption for runs that
// were stored encrypted (via age) — admins downloading an archive
// always get plaintext tar.gz, never the on-target ciphertext.
func (h *Handlers) DownloadBackupArchive(w http.ResponseWriter, r *http.Request) {
	if h.Backups == nil {
		writeError(w, http.StatusServiceUnavailable, "backups not configured")
		return
	}
	run, ok := h.runForAccess(w, r, rbac.PermBackupsDownload)
	if !ok {
		return
	}
	id := run.ID
	if !run.Restorable() {
		writeError(w, http.StatusConflict, backup.ErrNotRestorable.Error())
		return
	}
	src, err := h.Backups.ReadRun(r.Context(), id)
	if h.writeArchiveMissing(w, r, run, err) {
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer src.Close()
	h.audit(r, audit.ActionBackupDownload, "backup-run:"+strconv.FormatInt(id, 10), map[string]any{
		"job_id": run.JobID, "job_name": run.JobName,
	})
	filename := "backup-run-" + strconv.FormatInt(id, 10) + ".tar.gz"
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", `attachment; filename="`+filename+`"`)
	// Headers are flushed once copying starts; a failure can't become
	// a JSON error anymore, so the connection is cut instead: the client
	// must not take a truncated or mismatching file for a complete one.
	if _, err := io.Copy(w, src); err != nil {
		slog.Warn("backup download aborted", "run", id, "err", err)
		panic(http.ErrAbortHandler)
	}
}

type restoreRequest struct {
	DestVolume  string `json:"dest_volume"`
	TargetStack string `json:"target_stack"`
	HostID      string `json:"host_id"`
	Mode        string `json:"mode"`
	// AcceptUnverified confirms restoring a run without a recorded
	// checksum.
	AcceptUnverified bool `json:"accept_unverified"`
	// Volumes picks copy and node per volume of a cluster run.
	Volumes []backup.ClusterVolumeChoice `json:"volumes,omitempty"`
}

// RestoreBackup restores a volume run into dest_volume (default: the
// backed-up volume) on host_id (default: the host it was taken on).
func (h *Handlers) RestoreBackup(w http.ResponseWriter, r *http.Request) {
	h.restoreRun(w, r, false)
}

// RestoreStackBackup restores a stack run: files into the stack directory
// (target_stack, default: the source name), volumes onto the host.
func (h *Handlers) RestoreStackBackup(w http.ResponseWriter, r *http.Request) {
	h.restoreRun(w, r, true)
}

func (h *Handlers) restoreRun(w http.ResponseWriter, r *http.Request, stackOnly bool) {
	if h.Backups == nil {
		writeError(w, http.StatusServiceUnavailable, "backups not configured")
		return
	}
	run, ok := h.runForAccess(w, r, rbac.PermBackupsRestore)
	if !ok {
		return
	}
	id := run.ID
	var req restoreRequest
	if r.ContentLength != 0 {
		if err := decodeJSON(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid body")
			return
		}
	}
	if req.Mode != "" && req.Mode != "merge" && req.Mode != "replace" {
		writeError(w, http.StatusBadRequest, "mode must be merge or replace")
		return
	}
	if backup.HasSystemSource(run.Sources) {
		writeError(w, http.StatusConflict, backup.ErrSystemRestore.Error())
		return
	}
	kind := ""
	if len(run.Sources) > 0 {
		kind = run.Sources[0].Type
	}
	if run.ClusterID != "" {
		h.restoreClusterRun(w, r, run, kind, req, stackOnly)
		return
	}
	if stackOnly && kind != "stack" {
		writeError(w, http.StatusBadRequest, "run is not a stack backup")
		return
	}
	opts := backup.RestoreOptions{Target: req.DestVolume, HostID: req.HostID, Replace: req.Mode == "replace", AcceptUnverified: req.AcceptUnverified}
	if !h.callerIsAdmin(r) {
		opts.CheckVolume = h.newOwnVolumeCheck().checkRestore
	}
	if kind == "stack" {
		opts.Target = req.TargetStack
		if opts.Target == "" {
			opts.Target = req.DestVolume
		}
	}
	origin, err := h.Backups.RunHost(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if opts.HostID == "" {
		opts.HostID = origin
	}
	// runForAccess covered the origin host; writing changes the
	// destination host, which must be in scope too.
	if !h.requireHostAccess(w, r, opts.HostID) {
		return
	}
	if scopeReq := h.hostScopeReq(opts.HostID); !h.allowedOn(r, scopeReq) {
		h.writeScopeDenied(w, r, rbac.PermBackupsRestore, scopeReq, "")
		return
	}
	if kind == "stack" {
		if opts.Target == "" {
			opts.Target = run.Sources[0].Name
		}
		if !h.requireStackRestoreTarget(w, r, opts.Target, opts.HostID) {
			return
		}
		if source := run.Sources[0].Name; opts.Target != source && !h.requireSourceEnv(w, r, source, h.stackScopeReq(origin, source)) {
			return
		}
	}

	// Refused before an operation is recorded: the caller is only asked.
	if run.Restorable() && run.Unverified() && !opts.Replace && !opts.AcceptUnverified {
		writeUnverified(w)
		return
	}

	target := opts.Target
	if target == "" && len(run.Sources) > 0 {
		target = run.Sources[0].Name
	}
	op := h.Operations.Start(r.Context(), operations.Spec{
		Kind:   opBackupRestore,
		Target: target,
		Ref:    operations.BackupRunRef(id),
		HostID: opts.HostID,
		Actor:  opActor(r.Context()),
		Steps:  backup.RestoreSteps,
	})
	if kind == "stack" {
		op.AddSecrets(h.stackEnvValues(opts.Target)...)
	}
	// Detached from the request: a client that disconnects must not stop
	// the restore. A user can cancel it while it only reads.
	report, err := h.Backups.Restore(operations.WithOp(context.WithoutCancel(r.Context()), op), id, opts)
	op.Finish(err)
	var inUse *backup.VolumeInUseError
	switch {
	case h.writeArchiveMissing(w, r, run, err):
		return
	case errors.Is(err, errOwnVolume):
		h.denyPerm(w, r, rbac.PermSystemUpdate, err.Error())
		return
	case errors.Is(err, docker.ErrInvalidVolumeName):
		writeError(w, http.StatusBadRequest, "dest_volume must be a Docker volume name, not a path")
		return
	case errors.Is(err, spool.ErrNoSpace):
		writeError(w, http.StatusInsufficientStorage, err.Error())
		return
	case errors.Is(err, backup.ErrNotRestorable), errors.Is(err, backup.ErrSystemRestore), errors.Is(err, backup.ErrRestoreBusy),
		errors.Is(err, backup.ErrUnverifiedReplace), errors.Is(err, host.ErrAgentTooOld), errors.As(err, &inUse),
		errors.Is(err, operations.ErrCancelled):
		writeError(w, http.StatusConflict, err.Error())
		return
	case errors.Is(err, backup.ErrArchiveInvalid), errors.Is(err, backup.ErrArchiveMismatch):
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	case err != nil:
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	h.audit(r, audit.ActionBackupRestore, operations.BackupRunRef(id), map[string]string{
		"kind": report.Kind, "target": opts.Target, "host": report.HostID, "mode": report.Mode,
		"checksum": checksumState(run),
	})
	writeJSON(w, http.StatusOK, report)
}

// writeUnverified asks the caller to confirm restoring a run without a
// recorded checksum.
func writeUnverified(w http.ResponseWriter) {
	writeJSON(w, http.StatusConflict, map[string]string{"error": backup.ErrUnverified.Error(), "code": "backup_unverified"})
}

// checksumState is how a restore's audit entry names the run's checksum.
func checksumState(run *backup.Run) string {
	if run.Unverified() {
		return "none"
	}
	return "verified"
}

// requireStackRestoreTarget guards writing a stack's files from a backup:
// it replaces compose.yaml and .env like PUT /stacks/{name} (or creates
// the stack like POST /stacks), so it needs that permission and the
// stack's scope, on the restore host and on the host the stack is
// deployed to.
func (h *Handlers) requireStackRestoreTarget(w http.ResponseWriter, r *http.Request, stack, hostID string) bool {
	perm := rbac.PermStacksCreate
	if h.Stacks != nil {
		// A stack whose files can't be read, for example a .env the key
		// doesn't open, is still replaced.
		if h.Stacks.DirExists(stack) {
			perm = rbac.PermStacksUpdate
		}
	}
	if !middleware.Allowed(r.Context(), perm) {
		h.denyPerm(w, r, perm, "restoring stack "+stack+" needs the "+string(perm)+" permission")
		return false
	}
	if scopeReq := h.stackScopeReq("", stack); !h.allowedOn(r, scopeReq, perm) {
		h.writeScopeDenied(w, r, perm, scopeReq, "stack "+stack)
		return false
	}
	if !h.requireStackScope(w, r, perm, hostID, stack) {
		return false
	}
	if h.Deployments != nil {
		if dep, err := h.Deployments.Get(r.Context(), stack); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return false
		} else if dep != nil && (dep.TargetKind == stacks.TargetCluster || dep.HostID != hostID) {
			if res := h.stackTargetReq(dep.Target(), stack); !h.allowedOn(r, res, perm) {
				h.writeScopeDenied(w, r, perm, res, "stack "+stack)
				return false
			}
		}
	}
	return true
}

// requireSourceEnv guards restoring a stack's run as another stack: the
// target's readers then see the source's .env, so the caller must be
// allowed to read it (canReadStackEnv) where the run was taken.
func (h *Handlers) requireSourceEnv(w http.ResponseWriter, r *http.Request, source string, res rbac.Resource) bool {
	if middleware.AllowedOn(r.Context(), rbac.PermStacksDeploy, res) || middleware.AllowedOn(r.Context(), rbac.PermContainersEnv, res) {
		return true
	}
	h.denyPerm(w, r, rbac.PermContainersEnv, "restoring stack "+source+" under another name needs the right to read its environment")
	return false
}

// syncBackupNameNotice re-evaluates the shared-archive-folder notice after
// the set of jobs changed.
func (h *Handlers) syncBackupNameNotice(r *http.Request) {
	if err := h.Backups.SyncNameCollisionNotice(r.Context(), h.Notices); err != nil {
		slog.Warn("backup job name notice", "err", err)
	}
}

// checkBackupJobScope requires the job's host to be in the caller's scope.
// Hooks run commands inside containers, so they also need containers.exec
// and the caller needs containers.exec on every hook container.
func (h *Handlers) checkBackupJobScope(w http.ResponseWriter, r *http.Request, in backup.JobInput) bool {
	if in.ClusterID != "" {
		if !h.requireSourcesNotOwn(w, r, h.newOwnVolumeCheck(), in.HostID, in.ClusterID, in.Sources) {
			return false
		}
		return h.requireClusterHookExec(w, r, in) && h.requireClusterStopDeploy(w, r, in)
	}
	hostID := in.HostID
	if hostID == "" {
		hostID = "local"
	}
	if !h.requireHostAccess(w, r, hostID) {
		return false
	}
	if !h.requireSourcesNotOwn(w, r, h.newOwnVolumeCheck(), in.HostID, in.ClusterID, in.Sources) {
		return false
	}
	hooks := append(slices.Clone(in.PreHooks), in.PostHooks...)
	if len(hooks) == 0 {
		return true
	}
	if !middleware.Allowed(r.Context(), rbac.PermContainersExec) {
		h.denyPerm(w, r, rbac.PermContainersExec, "backup hooks run commands in containers and need the containers.exec permission")
		return false
	}
	for _, hk := range hooks {
		if hk.Service != "" {
			writeError(w, http.StatusBadRequest, backup.ErrHookServiceOnHost.Error())
			return false
		}
		if hk.Container == "" {
			writeError(w, http.StatusBadRequest, "hook container required")
			return false
		}
		// Inspect on the job's host: the hook runs there, and a container with
		// the same name elsewhere says nothing about it.
		req, ok := h.hookScopeReq(r, hostID, hk.Container)
		if !ok {
			writeError(w, http.StatusBadRequest, "hook container "+hk.Container+" not found on the job's host")
			return false
		}
		if !h.allowedOn(r, req, rbac.PermContainersExec) {
			h.writeScopeDenied(w, r, rbac.PermContainersExec, req, "container "+hk.Container)
			return false
		}
		if !h.requireNotOwnContainer(w, r, rbac.PermContainersExec, hostID, hk.Container) {
			return false
		}
	}
	return true
}

// requireClusterHookExec guards hooks of a cluster job: they run in tasks
// on any node the service lands on, so containers.exec is needed on the
// cluster (narrowed to the stack for a stack job), not on a node's host.
func (h *Handlers) requireClusterHookExec(w http.ResponseWriter, r *http.Request, in backup.JobInput) bool {
	hooks := append(slices.Clone(in.PreHooks), in.PostHooks...)
	if len(hooks) == 0 {
		return true
	}
	for _, hk := range hooks {
		if hk.Service == "" || hk.Container != "" {
			writeError(w, http.StatusBadRequest, backup.ErrClusterHookService.Error())
			return false
		}
	}
	if !middleware.Allowed(r.Context(), rbac.PermContainersExec) {
		h.denyPerm(w, r, rbac.PermContainersExec, "backup hooks run commands in containers and need the containers.exec permission")
		return false
	}
	res := clusterJobRes(in.ClusterID, in.Sources)
	if !h.allowedOn(r, res, rbac.PermContainersExec) {
		h.writeScopeDenied(w, r, rbac.PermContainersExec, res, "cluster "+in.ClusterID)
		return false
	}
	return true
}

// requireClusterStopDeploy guards the stop option: it scales the stack's
// services, which needs stacks.deploy on the stack, as a manual scale does.
func (h *Handlers) requireClusterStopDeploy(w http.ResponseWriter, r *http.Request, in backup.JobInput) bool {
	if !in.StopServices {
		return true
	}
	res := clusterJobRes(in.ClusterID, in.Sources)
	if !h.allowedOn(r, res, rbac.PermStacksDeploy) {
		h.writeScopeDenied(w, r, rbac.PermStacksDeploy, res, "cluster "+in.ClusterID)
		return false
	}
	return true
}

// checkStopServices refuses the stop option for a stack whose backed-up
// volumes a global or job service mounts: those can't be scaled to 0. It
// looks at the cluster when the option is turned on or the source moves.
func (h *Handlers) checkStopServices(w http.ResponseWriter, r *http.Request, prev *backup.Job, in backup.JobInput) bool {
	if !in.StopServices || (prev != nil && prev.StopServices && !jobPlacementChanged(prev, in)) {
		return true
	}
	if !backup.StopServicesApplies(in) {
		writeError(w, http.StatusBadRequest, backup.ErrStopServicesKind.Error())
		return false
	}
	check := h.Backups.CheckStopServices
	if h.stopCheck != nil {
		check = h.stopCheck
	}
	if err := check(r.Context(), in); err != nil {
		if errors.Is(err, backup.ErrStopServices) {
			writeError(w, http.StatusBadRequest, err.Error())
		} else {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("can't check the services of stack %s on cluster %s: %s", in.Sources[0].Name, in.ClusterID, err))
		}
		return false
	}
	return true
}

func (h *Handlers) hookScopeReq(r *http.Request, hostID, container string) (rbac.Resource, bool) {
	if h.Hosts == nil {
		return rbac.Resource{}, false
	}
	target, err := h.Hosts.Pick(hostID)
	if err != nil {
		return rbac.Resource{}, false
	}
	info, err := target.InspectContainer(r.Context(), container)
	if err != nil {
		return rbac.Resource{}, false
	}
	req := h.hostScopeReq(hostID)
	if info.Config != nil {
		req.StackName = info.Config.Labels["com.docker.compose.project"]
	}
	return req, true
}

// resolveJobTargetSecrets fills the redacted secrets of an inline target
// config from the job's previous inline config. A job that references a
// saved target (TargetID) has no inline config: the target holds it.
func resolveJobTargetSecrets(in *backup.JobInput, prev *backup.Job) error {
	if in.TargetID > 0 {
		return nil
	}
	var err error
	if in.TargetConfig, err = cleanConfig(in.TargetConfig, backupTargetFields); err != nil {
		return err
	}
	blank := blankedSecrets(in.TargetConfig)
	if prev != nil && prev.TargetID == 0 && prev.TargetType == in.TargetType {
		if in.TargetConfig, err = keepConfig(in.TargetConfig, prev.TargetConfig, backupTargetSecrets, backupTargetFields); err != nil {
			return err
		}
	}
	m := redact.ToMap(in.TargetConfig)
	for _, k := range blank {
		if s, _ := m[k].(string); s == "" {
			return fmt.Errorf("the saved %s was not included; pick the target again or re-enter it", k)
		}
	}
	return nil
}

// blankedSecrets lists the secret fields a client sent back redacted
// ("" plus "<field>_set": true).
func blankedSecrets(cfg any) []string {
	m := redact.ToMap(cfg)
	var out []string
	for _, k := range backupTargetSecrets {
		if set, _ := m[k+redact.SetSuffix].(bool); set {
			if s, _ := m[k].(string); s == "" {
				out = append(out, k)
			}
		}
	}
	return out
}

// stackEnvValues returns the .env values of a stack, masked in the output
// of operations that touch it.
func (h *Handlers) stackEnvValues(name string) []string {
	if h.Stacks == nil || name == "" {
		return nil
	}
	return operations.EnvValues(h.Stacks.EnvToMask(name))
}

// runTargetsVisible reports whether the caller may see the targets an
// archive-missing message about run can name: the one the run wrote to
// and the job's current one.
func (h *Handlers) runTargetsVisible(r *http.Request, run *backup.Run) bool {
	ids := []int64{run.TargetID}
	if job, err := h.Backups.GetJob(r.Context(), run.JobID); err == nil {
		ids = append(ids, job.TargetID)
	} else if !h.callerIsAdmin(r) {
		return false
	}
	for _, id := range ids {
		if id == 0 {
			continue
		}
		if visible, err := h.backupTargetVisible(r, id); err != nil || !visible {
			return false
		}
	}
	return true
}

// writeArchiveMissing answers a run whose archive is not where it was
// looked for: 404 with the explanation of where it most likely is, or 409
// run_job_deleted when the run's job is gone and nothing recorded leads to
// the archive. A caller who can't see the run's target gets no server or
// path.
func (h *Handlers) writeArchiveMissing(w http.ResponseWriter, r *http.Request, run *backup.Run, err error) bool {
	status, code := http.StatusNotFound, "archive_not_found"
	switch {
	case errors.Is(err, backup.ErrRunJobGone):
		status, code = http.StatusConflict, "run_job_deleted"
	case errors.Is(err, backup.ErrArchiveGone):
		status, code = http.StatusConflict, "archive_missing"
	case !errors.Is(err, backup.ErrArchiveMissing):
		return false
	}
	msg := err.Error()
	if run != nil && !h.runTargetsVisible(r, run) {
		msg = hiddenArchiveReason(run.ID)
	}
	writeJSON(w, status, map[string]string{"error": msg, "code": code})
	return true
}

func hiddenArchiveReason(runID int64) string {
	return fmt.Sprintf("the archive of run %d can't be read where it was written; an admin can see the details", runID)
}
