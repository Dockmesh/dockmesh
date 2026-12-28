package backup

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/dockmesh/dockmesh/internal/backup/targets"
	"github.com/dockmesh/dockmesh/internal/secrets"
)

// store keeps jobs and runs. Target credentials in a job's config are
// encrypted with sec, like those of saved targets.
type store struct {
	db  *sql.DB
	sec *secrets.Service
}

func newStore(db *sql.DB, sec *secrets.Service) *store { return &store{db: db, sec: sec} }

func (s *store) targets() *targets.TargetStore { return targets.NewTargetStore(s.db, s.sec) }

// -----------------------------------------------------------------------------
// jobs
// -----------------------------------------------------------------------------

func (s *store) listJobs(ctx context.Context) ([]Job, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, name, COALESCE(host_id, ''), cluster_id, shared_volumes, stop_services, COALESCE(target_id, 0), target_type, target_config, sources, schedule,
		       retention_count, retention_days, encrypt, pre_hooks, post_hooks,
		       enabled, COALESCE(needs_review, 0), COALESCE(review_reason, ''),
		       COALESCE(review_acked, 0),
		       last_run_at, next_run_at, created_at, updated_at
		FROM backup_jobs WHERE deleted_at IS NULL ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Job{}
	for rows.Next() {
		j, err := s.scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *j)
	}
	return out, rows.Err()
}

func (s *store) getJob(ctx context.Context, id int64) (*Job, error) {
	return s.queryJob(ctx, id, false)
}

// getJobForRun also returns deleted jobs: their runs stay restorable and
// need the job's target.
// jobsUsingTarget returns every job that writes to the target, deleted
// ones included, and every job with kept archives written to it: their
// runs still read from it with its settings.
func (s *store) jobsUsingTarget(ctx context.Context, targetID int64) ([]Job, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id FROM backup_jobs WHERE target_id = ? OR id IN (
			SELECT job_id FROM backup_runs WHERE target_id = ?
			  AND status IN ('success', 'success_with_warnings') AND pruned_at IS NULL
			  AND COALESCE(target_path, '') != '')
		ORDER BY id`, targetID, targetID)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]Job, 0, len(ids))
	for _, id := range ids {
		j, err := s.getJobForRun(ctx, id)
		if err != nil {
			return nil, err
		}
		out = append(out, *j)
	}
	return out, nil
}

func (s *store) getJobForRun(ctx context.Context, id int64) (*Job, error) {
	return s.queryJob(ctx, id, true)
}

func (s *store) queryJob(ctx context.Context, id int64, includeDeleted bool) (*Job, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, name, COALESCE(host_id, ''), cluster_id, shared_volumes, stop_services, COALESCE(target_id, 0), target_type, target_config, sources, schedule,
		       retention_count, retention_days, encrypt, pre_hooks, post_hooks,
		       enabled, COALESCE(needs_review, 0), COALESCE(review_reason, ''),
		       COALESCE(review_acked, 0),
		       last_run_at, next_run_at, created_at, updated_at
		FROM backup_jobs WHERE id = ? AND (? OR deleted_at IS NULL)`, id, includeDeleted)
	j, err := s.scanJob(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrJobNotFound
	}
	return j, err
}

func (s *store) createJob(ctx context.Context, in JobInput) (int64, error) {
	tcfg, err := targets.SealConfig(s.sec, in.TargetConfig)
	if err != nil {
		return 0, err
	}
	srcs := jobSourcesJSON(in.Sources, in.SavedByAdmin, in.approvedOwn)
	pre, _ := json.Marshal(in.PreHooks)
	post, _ := json.Marshal(in.PostHooks)
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO backup_jobs
			(name, host_id, cluster_id, shared_volumes, stop_services, target_id, target_type, target_config, sources, schedule,
			 retention_count, retention_days, encrypt, pre_hooks, post_hooks, enabled)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		in.Name, in.HostID, in.ClusterID, sharedJSON(in.SharedVolumes), boolInt(in.StopServices), nullID(in.TargetID), in.TargetType, tcfg, srcs, in.Schedule,
		in.RetentionCount, in.RetentionDays, boolInt(in.Encrypt),
		string(pre), string(post), boolInt(in.Enabled))
	if err != nil {
		return 0, err
	}
	id, _ := res.LastInsertId()
	return id, nil
}

// updateJob saves in; switched records that the job moved to another
// target. schedule_since is when the current schedule took effect: a new
// expression or a job switched on again.
func (s *store) updateJob(ctx context.Context, id int64, in JobInput, switched bool) error {
	tcfg, err := targets.SealConfig(s.sec, in.TargetConfig)
	if err != nil {
		return err
	}
	srcs := jobSourcesJSON(in.Sources, in.SavedByAdmin, in.approvedOwn)
	pre, _ := json.Marshal(in.PreHooks)
	post, _ := json.Marshal(in.PostHooks)
	_, err = s.db.ExecContext(ctx, `
		UPDATE backup_jobs SET
			name = ?, host_id = ?, cluster_id = ?, shared_volumes = ?, stop_services = ?, target_id = ?, target_type = ?, target_config = ?, sources = ?,
			schedule = ?, retention_count = ?, retention_days = ?,
			encrypt = ?, pre_hooks = ?, post_hooks = ?, enabled = ?,
			target_changed_at = CASE WHEN ? THEN CURRENT_TIMESTAMP ELSE target_changed_at END,
			schedule_since = CASE WHEN schedule != ? OR (enabled = 0 AND ?) THEN CURRENT_TIMESTAMP ELSE schedule_since END,
			updated_at = CURRENT_TIMESTAMP
		WHERE id = ?`,
		in.Name, in.HostID, in.ClusterID, sharedJSON(in.SharedVolumes), boolInt(in.StopServices), nullID(in.TargetID), in.TargetType, tcfg, srcs, in.Schedule,
		in.RetentionCount, in.RetentionDays, boolInt(in.Encrypt),
		string(pre), string(post), boolInt(in.Enabled), switched, in.Schedule, in.Enabled, id)
	return err
}

// deleteJob hides the job and frees its name; a job with no archive left
// is removed for good.
func (s *store) deleteJob(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `
		DELETE FROM backup_jobs WHERE id = ? AND deleted_at IS NULL AND NOT EXISTS (
			SELECT 1 FROM backup_runs WHERE job_id = ? AND pruned_at IS NULL
			  AND COALESCE(target_path, '') != '')`, id, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return nil
	}
	res, err = s.db.ExecContext(ctx, `
		UPDATE backup_jobs SET deleted_at = CURRENT_TIMESTAMP, enabled = 0,
			name = name || ' (deleted #' || id || ')'
		WHERE id = ? AND deleted_at IS NULL`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrJobNotFound
	}
	return nil
}

func (s *store) updateJobRunTimes(ctx context.Context, id int64, last, next *time.Time) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE backup_jobs SET last_run_at = ?, next_run_at = ? WHERE id = ?`,
		last, next, id)
	return err
}

// -----------------------------------------------------------------------------
// run logs
// -----------------------------------------------------------------------------

// RunLogEntry is one captured line of a backup run.
type RunLogEntry struct {
	ID     int64     `json:"id"`
	TS     time.Time `json:"ts"`
	Stream string    `json:"stream"`
	Line   string    `json:"line"`
}

// appendRunLog inserts a single log row. Best-effort: errors are
// returned so callers can choose to log them, but the executor's caller
// must not treat a log-write failure as a backup failure.
func (s *store) appendRunLog(ctx context.Context, runID int64, stream, line string) error {
	if line == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO backup_run_logs (run_id, stream, line) VALUES (?, ?, ?)`,
		runID, stream, line)
	return err
}

// listRunLogs returns all captured lines for a run in chronological
// order (by insertion id, which matches ts ordering since the executor
// writes serially).
func (s *store) listRunLogs(ctx context.Context, runID int64) ([]RunLogEntry, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, ts, stream, line FROM backup_run_logs
		 WHERE run_id = ? ORDER BY id ASC`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RunLogEntry
	for rows.Next() {
		var e RunLogEntry
		if err := rows.Scan(&e.ID, &e.TS, &e.Stream, &e.Line); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// -----------------------------------------------------------------------------
// runs
// -----------------------------------------------------------------------------

func (s *store) startRun(ctx context.Context, j *Job) (int64, error) {
	srcs := runSourcesJSON(j.Sources, nil)
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO backup_runs (job_id, job_name, host_id, cluster_id, status, sources_json, encrypted)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		j.ID, j.Name, runHostID(j), j.ClusterID, StatusRunning, srcs, boolInt(j.Encrypt))
	if err != nil {
		return 0, err
	}
	id, _ := res.LastInsertId()
	return id, nil
}

// failInterruptedRuns fails runs left in state running by a process that
// stopped mid-run. Their target_path stays without a hash, so the next
// retention pass of the job removes the partial archive. Services such a
// run had scaled to 0 go to the repair pass.
func (s *store) failInterruptedRuns(ctx context.Context) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := claimInterruptedScaled(ctx, tx); err != nil {
		return 0, err
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE backup_runs SET status = ?, finished_at = ?, sha256 = '',
			error = 'interrupted: the server stopped during this run'
		WHERE status = ?`, StatusFailed, time.Now(), StatusRunning)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	return n, tx.Commit()
}

func (s *store) setRunPath(ctx context.Context, runID int64, path string, loc *RunLocation) error {
	tid, raw := marshalLocation(loc)
	_, err := s.db.ExecContext(ctx,
		`UPDATE backup_runs SET target_path = ?, target_id = ?, target_location = ? WHERE id = ?`,
		path, tid, raw, runID)
	return err
}

func (s *store) setRunLocation(ctx context.Context, runID int64, loc *RunLocation) error {
	tid, raw := marshalLocation(loc)
	_, err := s.db.ExecContext(ctx,
		`UPDATE backup_runs SET target_id = ?, target_location = ? WHERE id = ?`, tid, raw, runID)
	return err
}

// finishRun records the outcome; sha covers the archive as stored on the
// target, loc is where it was written. A location recorded at the start
// of the run is kept: it may hold the SFTP host key.
func (s *store) finishRun(ctx context.Context, runID int64, status string, size int64, path, sha string, loc *RunLocation, runErr error) error {
	now := time.Now()
	var errStr string
	if runErr != nil {
		errStr = runErr.Error()
	}
	tid, raw := marshalLocation(loc)
	_, err := s.db.ExecContext(ctx, `
		UPDATE backup_runs SET status = ?, finished_at = ?, size_bytes = ?,
			target_path = ?, sha256 = ?, error = ?,
			target_id = COALESCE(target_id, ?), target_location = COALESCE(target_location, ?)
		WHERE id = ?`,
		status, now, size, path, sha, errStr, tid, raw, runID)
	return err
}

// keptRuns returns the job's runs whose archive is still on the target,
// newest first. Retention only deletes files listed here, so it can't
// touch another job's archives or files Dockmesh didn't record. Runs
// whose archive was found missing have nothing to delete.
func (s *store) keptRuns(ctx context.Context, jobID int64) ([]Run, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, target_path, finished_at, started_at, target_id, target_location,
		       COALESCE(sha256, ''), COALESCE(size_bytes, 0)
		FROM backup_runs
		WHERE job_id = ? AND status IN ('success', 'success_with_warnings')
		  AND pruned_at IS NULL AND archive_missing_at IS NULL AND COALESCE(target_path, '') != ''
		ORDER BY id DESC`, jobID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Run
	for rows.Next() {
		var r Run
		var finished sql.NullTime
		var tid sql.NullInt64
		var loc sql.NullString
		if err := rows.Scan(&r.ID, &r.TargetPath, &finished, &r.StartedAt, &tid, &loc, &r.SHA256, &r.SizeBytes); err != nil {
			return nil, err
		}
		if finished.Valid {
			r.FinishedAt = &finished.Time
		}
		r.Location = unmarshalLocation(tid, loc)
		out = append(out, r)
	}
	return out, rows.Err()
}

// partialRuns lists failed runs that still point at a file: partials that
// could not be deleted when the run failed (no hash means the archive
// never completed).
func (s *store) partialRuns(ctx context.Context, jobID int64) ([]Run, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, target_path, started_at, target_id, target_location FROM backup_runs
		WHERE job_id = ? AND status = 'failed' AND pruned_at IS NULL
		  AND COALESCE(target_path, '') != '' AND COALESCE(sha256, '') = ''`, jobID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Run
	for rows.Next() {
		var r Run
		var tid sql.NullInt64
		var loc sql.NullString
		if err := rows.Scan(&r.ID, &r.TargetPath, &r.StartedAt, &tid, &loc); err != nil {
			return nil, err
		}
		r.Location = unmarshalLocation(tid, loc)
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *store) markPruned(ctx context.Context, runID int64) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE backup_runs SET pruned_at = CURRENT_TIMESTAMP, archive_missing_at = NULL, archive_missing_reason = NULL WHERE id = ?`, runID)
	return err
}

// markArchiveMissing records that run's archive was not where it was
// looked for; the first time it was found missing is kept.
func (s *store) markArchiveMissing(ctx context.Context, runID int64, reason string) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE backup_runs SET archive_missing_at = COALESCE(archive_missing_at, CURRENT_TIMESTAMP),
			archive_missing_reason = ?
		WHERE id = ? AND pruned_at IS NULL`, reason, runID)
	return err
}

func (s *store) clearArchiveMissing(ctx context.Context, runID int64) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE backup_runs SET archive_missing_at = NULL, archive_missing_reason = NULL
		WHERE id = ? AND archive_missing_at IS NOT NULL`, runID)
	return err
}

// removeMissingRun deletes a run whose archive was found missing, with
// its log.
func (s *store) removeMissingRun(ctx context.Context, runID int64) error {
	res, err := s.db.ExecContext(ctx, `
		DELETE FROM backup_runs WHERE id = ? AND archive_missing_at IS NOT NULL AND pruned_at IS NULL`, runID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrArchivePresent
	}
	return nil
}

func (s *store) listRuns(ctx context.Context, limit int) ([]Run, error) {
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	return s.queryRuns(ctx, `
		SELECT id, job_id, job_name, host_id, cluster_id, status, started_at, finished_at,
		       size_bytes, COALESCE(target_path, ''), COALESCE(sha256, ''),
		       encrypted, COALESCE(error, ''), sources_json, pruned_at,
		       target_id, target_location, archive_missing_at, COALESCE(archive_missing_reason, '')
		FROM backup_runs ORDER BY id DESC LIMIT ?`, limit)
}

// latestRuns returns the most recent run of every job that has one.
func (s *store) latestRuns(ctx context.Context) ([]Run, error) {
	return s.queryRuns(ctx, `
		SELECT id, job_id, job_name, host_id, cluster_id, status, started_at, finished_at,
		       size_bytes, COALESCE(target_path, ''), COALESCE(sha256, ''),
		       encrypted, COALESCE(error, ''), sources_json, pruned_at,
		       target_id, target_location, archive_missing_at, COALESCE(archive_missing_reason, '')
		FROM backup_runs
		WHERE id IN (SELECT MAX(id) FROM backup_runs GROUP BY job_id)
		ORDER BY id DESC`)
}

func (s *store) queryRuns(ctx context.Context, query string, args ...any) ([]Run, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Run{}
	for rows.Next() {
		var r Run
		var finished, pruned, missingAt sql.NullTime
		var encInt int
		var srcs string
		var tid sql.NullInt64
		var loc sql.NullString
		if err := rows.Scan(&r.ID, &r.JobID, &r.JobName, &r.HostID, &r.ClusterID, &r.Status, &r.StartedAt,
			&finished, &r.SizeBytes, &r.TargetPath, &r.SHA256, &encInt, &r.Error, &srcs, &pruned, &tid, &loc,
			&missingAt, &r.ArchiveMissingReason); err != nil {
			return nil, err
		}
		if missingAt.Valid {
			t := missingAt.Time
			r.ArchiveMissingAt = &t
		}
		r.TargetID, r.Location = tid.Int64, unmarshalLocation(tid, loc)
		if finished.Valid {
			t := finished.Time
			r.FinishedAt = &t
		}
		if pruned.Valid {
			t := pruned.Time
			r.PrunedAt = &t
		}
		r.Encrypted = encInt == 1
		var flags storedSource
		r.Sources, flags = parseSources(srcs)
		r.ownVolumes = flags.OwnVolumes
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *store) getRun(ctx context.Context, id int64) (*Run, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, job_id, job_name, host_id, cluster_id, status, started_at, finished_at,
		       size_bytes, COALESCE(target_path, ''), COALESCE(sha256, ''),
		       encrypted, COALESCE(error, ''), sources_json, pruned_at,
		       target_id, target_location, archive_missing_at, COALESCE(archive_missing_reason, '')
		FROM backup_runs WHERE id = ?`, id)
	var r Run
	var finished, pruned, missingAt sql.NullTime
	var encInt int
	var srcs string
	var tid sql.NullInt64
	var loc sql.NullString
	if err := row.Scan(&r.ID, &r.JobID, &r.JobName, &r.HostID, &r.ClusterID, &r.Status, &r.StartedAt,
		&finished, &r.SizeBytes, &r.TargetPath, &r.SHA256, &encInt, &r.Error, &srcs, &pruned, &tid, &loc,
		&missingAt, &r.ArchiveMissingReason); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrRunNotFound
		}
		return nil, err
	}
	if missingAt.Valid {
		t := missingAt.Time
		r.ArchiveMissingAt = &t
	}
	if finished.Valid {
		t := finished.Time
		r.FinishedAt = &t
	}
	if pruned.Valid {
		t := pruned.Time
		r.PrunedAt = &t
	}
	r.TargetID, r.Location = tid.Int64, unmarshalLocation(tid, loc)
	r.Encrypted = encInt == 1
	var flags storedSource
	r.Sources, flags = parseSources(srcs)
	r.ownVolumes = flags.OwnVolumes
	return &r, nil
}

// -----------------------------------------------------------------------------
// helpers
// -----------------------------------------------------------------------------

type rowScanner interface {
	Scan(dest ...any) error
}

func (s *store) scanJob(r rowScanner) (*Job, error) {
	var j Job
	var tcfg, srcs, pre, post, shared string
	var enabled, encrypt, needsReview, reviewAcked, stop int
	var lastRun, nextRun sql.NullTime
	if err := r.Scan(
		&j.ID, &j.Name, &j.HostID, &j.ClusterID, &shared, &stop, &j.TargetID, &j.TargetType, &tcfg, &srcs, &j.Schedule,
		&j.RetentionCount, &j.RetentionDays, &encrypt, &pre, &post,
		&enabled, &needsReview, &j.ReviewReason, &reviewAcked,
		&lastRun, &nextRun, &j.CreatedAt, &j.UpdatedAt,
	); err != nil {
		return nil, err
	}
	j.Enabled = enabled == 1
	j.StopServices = stop == 1
	j.Encrypt = encrypt == 1
	j.NeedsReview = needsReview == 1
	j.ReviewAcked = reviewAcked == 1
	j.TargetConfig, j.unreadable = targets.OpenConfigLenient(s.sec, tcfg)
	if len(j.unreadable) > 0 {
		j.CredentialsError = "stored target " + strings.Join(j.unreadable, ", ") + " can't be decrypted (check the secrets key)"
		slog.Warn("backup job target credentials can't be decrypted", "job", j.Name, "fields", j.unreadable)
	}
	var flags storedSource
	j.Sources, flags = parseSources(srcs)
	j.savedByAdmin, j.approvedOwn = flags.SavedByAdmin, flags.ApprovedOwn
	_ = json.Unmarshal([]byte(shared), &j.SharedVolumes)
	if j.SharedVolumes == nil {
		j.SharedVolumes = []string{}
	}
	_ = json.Unmarshal([]byte(pre), &j.PreHooks)
	_ = json.Unmarshal([]byte(post), &j.PostHooks)
	if lastRun.Valid {
		t := lastRun.Time
		j.LastRunAt = &t
	}
	if nextRun.Valid {
		t := nextRun.Time
		j.NextRunAt = &t
	}
	return &j, nil
}

// storedSource is a source as the jobs and runs tables keep it, with what
// Dockmesh recorded about the job or the run. The flags stay off the API
// types, so no request can set them, and in this column, so a server that
// goes back to an earlier version of its release line still reads it.
type storedSource struct {
	Source
	SavedByAdmin *bool     `json:"saved_by_admin,omitempty"`
	ApprovedOwn  *[]string `json:"approved_own,omitempty"`
	OwnVolumes   *bool     `json:"own_volumes,omitempty"`
}

func jobSourcesJSON(sources []Source, savedByAdmin *bool, approvedOwn *[]string) string {
	return sourcesJSON(sources, storedSource{SavedByAdmin: savedByAdmin, ApprovedOwn: approvedOwn})
}

func runSourcesJSON(sources []Source, ownVolumes *bool) string {
	return sourcesJSON(sources, storedSource{OwnVolumes: ownVolumes})
}

func sourcesJSON(sources []Source, flags storedSource) string {
	out := make([]storedSource, 0, len(sources))
	for _, src := range sources {
		flags.Source = src
		out = append(out, flags)
	}
	b, _ := json.Marshal(out)
	return string(b)
}

// parseSources returns the sources and the flags all of them carry.
func parseSources(raw string) (sources []Source, flags storedSource) {
	var stored []storedSource
	_ = json.Unmarshal([]byte(raw), &stored)
	if stored != nil {
		sources = make([]Source, 0, len(stored))
	}
	for _, st := range stored {
		sources, flags = append(sources, st.Source), st
	}
	return sources, flags
}

// approveJob marks a job as saved by an admin with the own volumes in
// approved, unless it was saved again since j was read.
func (s *store) approveJob(ctx context.Context, j *Job, approved *[]string) error {
	yes := true
	_, err := s.db.ExecContext(ctx, `UPDATE backup_jobs SET sources = ? WHERE id = ? AND sources = ?`,
		jobSourcesJSON(j.Sources, &yes, approved), j.ID, jobSourcesJSON(j.Sources, j.savedByAdmin, j.approvedOwn))
	if err == nil {
		j.savedByAdmin, j.approvedOwn = &yes, approved
	}
	return err
}

// revokeApprovals marks job jobID and the jobs that write to targetID, each
// 0 for none, as not saved by an admin.
func (s *store) revokeApprovals(ctx context.Context, jobID, targetID int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE backup_jobs SET sources = (
		SELECT json_group_array(json_set(json_remove(value, '$.approved_own'), '$.saved_by_admin', json('false'))) FROM json_each(backup_jobs.sources)
	) WHERE id = ? OR (? > 0 AND target_id = ?)`, jobID, targetID, targetID)
	return err
}

// keptRunHoldsOwn reports whether a kept archive of the job or target,
// named by column and id, is known to hold one of Dockmesh's own volumes.
func (s *store) keptRunHoldsOwn(ctx context.Context, column string, id int64) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM backup_runs WHERE `+column+` = ? AND pruned_at IS NULL
		AND status IN (?, ?) AND sources_json LIKE '%"own_volumes":true%'`, id, StatusSuccess, StatusSuccessWithWarnings).Scan(&n)
	return n > 0, err
}

func (s *store) setRunOwnVolumes(ctx context.Context, runID int64, sources []Source, own bool) error {
	_, err := s.db.ExecContext(ctx, `UPDATE backup_runs SET sources_json = ? WHERE id = ?`, runSourcesJSON(sources, &own), runID)
	return err
}

// sharedJSON stores the shared-volume list; never NULL.
func sharedJSON(names []string) string {
	if len(names) == 0 {
		return "[]"
	}
	b, _ := json.Marshal(names)
	return string(b)
}

// runHostID is the host a run of j is recorded on; runs of cluster jobs
// read from several hosts and record none.
func runHostID(j *Job) string {
	if j.ClusterID != "" {
		return ""
	}
	return defaultStr(j.HostID, "local")
}

func nullID(id int64) any {
	if id <= 0 {
		return nil
	}
	return id
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (s *store) setJobEnabled(ctx context.Context, id int64, enabled bool) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE backup_jobs SET enabled = ?, updated_at = CURRENT_TIMESTAMP,
			schedule_since = CASE WHEN enabled = 0 AND ? THEN CURRENT_TIMESTAMP ELSE schedule_since END
		 WHERE id = ?`,
		boolInt(enabled), enabled, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrJobNotFound
	}
	return nil
}

func (s *store) restartSchedules(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `UPDATE backup_jobs SET schedule_since = CURRENT_TIMESTAMP WHERE deleted_at IS NULL`)
	return err
}

// markJobNeedsReview flags a job for operator review with a reason.
func (s *store) markJobNeedsReview(ctx context.Context, id int64, reason string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE backup_jobs SET needs_review = 1, review_reason = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
		reason, id)
	return err
}

// unflagJobReview drops a review flag without marking the job reviewed or
// touching updated_at.
func (s *store) unflagJobReview(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE backup_jobs SET needs_review = 0, review_reason = '' WHERE id = ?`, id)
	return err
}

// createdBeforeMigration reports whether created lies before the named
// migration was applied to this database; false when it never was.
func (s *store) createdBeforeMigration(ctx context.Context, created time.Time, migration string) (bool, error) {
	var applied time.Time
	err := s.db.QueryRowContext(ctx,
		`SELECT applied_at FROM schema_migrations WHERE version = ?`, migration).Scan(&applied)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return created.Before(applied), nil
}

// clearJobReview drops the review flag and sets review_acked so the
// boot-time migration leaves this job alone forever. Called when the
// operator picks Keep or Disable in the UI.
func (s *store) clearJobReview(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE backup_jobs SET needs_review = 0, review_reason = '', review_acked = 1, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
		id)
	return err
}

func (s *store) setJobTargetConfig(ctx context.Context, id int64, cfg any) error {
	b, err := targets.SealConfig(s.sec, cfg)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx,
		`UPDATE backup_jobs SET target_config = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`, b, id)
	return err
}

// -----------------------------------------------------------------------------
// copies of cluster runs
// -----------------------------------------------------------------------------

// setRunCopies records the copies a cluster run planned, replacing any
// recorded before.
func (s *store) setRunCopies(ctx context.Context, runID int64, copies []RunCopy) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM backup_run_copies WHERE run_id = ?`, runID); err != nil {
		return err
	}
	for _, c := range copies {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO backup_run_copies (run_id, volume, class, node_id, node_name, host_id, entry, size_bytes, sha256)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			runID, c.Volume, c.Class, c.NodeID, c.NodeName, c.HostID, c.Entry, c.SizeBytes, c.SHA256); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// setCopyResult records the size and hash of one archived copy.
func (s *store) setCopyResult(ctx context.Context, runID int64, entry string, size int64, sum string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE backup_run_copies SET size_bytes = ?, sha256 = ? WHERE run_id = ? AND entry = ?`,
		size, sum, runID, entry)
	return err
}

func (s *store) runCopies(ctx context.Context, runID int64) ([]RunCopy, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT volume, class, node_id, node_name, host_id, entry, size_bytes, sha256
		FROM backup_run_copies WHERE run_id = ? ORDER BY volume, node_name, entry`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RunCopy
	for rows.Next() {
		var c RunCopy
		if err := rows.Scan(&c.Volume, &c.Class, &c.NodeID, &c.NodeName, &c.HostID, &c.Entry, &c.SizeBytes, &c.SHA256); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
