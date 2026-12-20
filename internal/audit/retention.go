package audit

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/dockmesh/dockmesh/internal/db"
	"github.com/dockmesh/dockmesh/internal/layout"
)

// Retention setting keys (P.11.13). Stored in the `settings` table.
const (
	RetentionModeKey    = "audit.retention_mode"     // forever | days | archive_local | archive_target
	RetentionDaysKey    = "audit.retention_days"     // int — applicable for 'days' and 'archive_*'
	RetentionTargetKey  = "audit.retention_target_id" // backup_targets.id when mode = archive_target
	RetentionLocalDir   = "audit.retention_local_dir" // path when mode = archive_local (default: <data dir>/audit-archive)
	ActionChainBridge   = "audit.chain_bridge"
)

// RetentionConfig is the typed view of the settings. Zero value =
// forever retention.
type RetentionConfig struct {
	Mode      string `json:"mode"`                  // forever|days|archive_local|archive_target
	Days      int    `json:"days,omitempty"`
	TargetID  int64  `json:"target_id,omitempty"`
	LocalDir  string `json:"local_dir,omitempty"`
}

// RetentionPreview reports how many rows would be affected by the next
// retention job run without changing anything.
type RetentionPreview struct {
	Mode        string    `json:"mode"`
	CutoffAt    time.Time `json:"cutoff_at,omitempty"`
	WouldPrune  int       `json:"would_prune"`
	TotalRows   int       `json:"total_rows"`
	OldestAt    time.Time `json:"oldest_at,omitempty"`
}

// RetentionResult is what RunRetentionJob returns on success.
type RetentionResult struct {
	Mode         string    `json:"mode"`
	CutoffAt     time.Time `json:"cutoff_at,omitempty"`
	Pruned       int       `json:"pruned"`
	Archived     bool      `json:"archived"`
	ArchivePath  string    `json:"archive_path,omitempty"`
	BridgeRowID  int64     `json:"bridge_row_id,omitempty"`
	DurationMS   int64     `json:"duration_ms"`
}

// TargetWriter is the minimal interface the retention service needs to
// ship NDJSON to a backup_target. The backup package's target adapters
// implement it natively; we keep a tiny interface here so audit doesn't
// depend on backup.
type TargetWriter interface {
	WriteFile(ctx context.Context, targetID int64, name string, body io.Reader) error
}

// SettingsReader is the subset of *settings.Store the retention code
// uses. Interface rather than a direct import to avoid coupling.
type SettingsReader interface {
	Get(key, def string) string
}

// Retention runs the periodic prune + archive job. Wired separately
// from the core Service so the core stays focused on writing /
// verifying entries.
type Retention struct {
	db       *sql.DB
	audit    *Service
	settings SettingsReader
	targets  TargetWriter // may be nil — then archive_target mode errors out
	dataDir  string

	running sync.Mutex
	stop    chan struct{}
}

// NewRetention builds the retention job. dataDir is the server's data
// directory; archive_local without a folder writes below it.
func NewRetention(db *sql.DB, audit *Service, settings SettingsReader, targets TargetWriter, dataDir string) *Retention {
	return &Retention{
		db:       db,
		audit:    audit,
		settings: settings,
		targets:  targets,
		dataDir:  dataDir,
		stop:     make(chan struct{}),
	}
}

// legacyLocalDir is the old working-directory fallback.
const legacyLocalDir = "data/audit-archive"

// DefaultLocalDir is the folder archive_local writes to when none is set.
// An install that already archived into the old working-directory
// fallback keeps writing there, so its archives stay in one place.
func (r *Retention) DefaultLocalDir() string {
	if legacy, err := filepath.Abs(legacyLocalDir); err == nil {
		if fi, err := os.Stat(legacy); err == nil && fi.IsDir() {
			return legacy
		}
	}
	return r.DataDirDefault()
}

// DataDirDefault is the default archive folder below the data dir.
func (r *Retention) DataDirDefault() string { return filepath.Join(r.dataDir, "audit-archive") }

// CheckLocalDir refuses an archive directory the server unit could not be
// written with: the unit writer adds it to ReadWritePaths.
// A nil Retention checks without the data dir.
func (r *Retention) CheckLocalDir(dir string) error {
	if dir == "" {
		return nil
	}
	var dataDir string
	if r != nil {
		dataDir = r.dataDir
	}
	return layout.CheckWritablePath(dir, dataDir)
}

// Start launches the daily ticker. Runs at 03:00 local time each day.
func (r *Retention) Start(ctx context.Context) {
	go func() {
		for {
			wait := untilNext0300(time.Now())
			select {
			case <-ctx.Done():
				return
			case <-r.stop:
				return
			case <-time.After(wait):
				if _, err := r.Run(ctx); err != nil {
					slog.Warn("audit retention run", "err", err)
				}
			}
		}
	}()
}

func (r *Retention) Stop() { close(r.stop) }

// untilNext0300 returns the duration from now until the next 03:00
// server-local. Used so we don't have to import the cron package just
// for one job.
func untilNext0300(now time.Time) time.Duration {
	target := time.Date(now.Year(), now.Month(), now.Day(), 3, 0, 0, 0, now.Location())
	if !target.After(now) {
		target = target.AddDate(0, 0, 1)
	}
	return target.Sub(now)
}

// Config reads the current retention config from settings.
func (r *Retention) Config() RetentionConfig {
	cfg := RetentionConfig{
		Mode:     r.settings.Get(RetentionModeKey, "forever"),
		LocalDir: r.settings.Get(RetentionLocalDir, ""),
	}
	if v := r.settings.Get(RetentionDaysKey, ""); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.Days = n
		}
	}
	if v := r.settings.Get(RetentionTargetKey, ""); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			cfg.TargetID = n
		}
	}
	return cfg
}

// Preview returns the would-prune count without touching the table.
func (r *Retention) Preview(ctx context.Context) (*RetentionPreview, error) {
	cfg := r.Config()
	out := &RetentionPreview{Mode: cfg.Mode}
	var total int
	if err := r.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_log`).Scan(&total); err != nil {
		return nil, err
	}
	out.TotalRows = total
	var oldest sql.NullTime
	if err := r.db.QueryRowContext(ctx,
		`SELECT ts FROM audit_log ORDER BY id ASC LIMIT 1`).Scan(&oldest); err == nil && oldest.Valid {
		out.OldestAt = oldest.Time
	}
	if cfg.Mode == "forever" || cfg.Days <= 0 {
		return out, nil
	}
	out.CutoffAt = time.Now().AddDate(0, 0, -cfg.Days)
	var p prunable
	if err := r.audit.withSnapshot(ctx, func(snap logSnapshot) (err error) {
		p, err = r.prunable(ctx, snap, out.CutoffAt)
		return err
	}); err != nil {
		return nil, err
	}
	out.WouldPrune = p.count
	return out, nil
}

// prunable is the run of entries a retention run removes, from the start of
// the log on. Removing only such a run leaves no gap in the chain.
type prunable struct {
	count    int
	lastID   int64
	lastHash string
}

func (r *Retention) prunable(ctx context.Context, snap logSnapshot, cutoff time.Time) (prunable, error) {
	var p prunable
	var id sql.NullInt64
	var rowHash sql.NullString
	// An entry dated in the future doesn't hold back the older ones after it.
	err := snap.QueryRowContext(ctx, `
		WITH last AS (
			SELECT MAX(id) AS id FROM audit_log NOT INDEXED
			 WHERE ts < ? AND id < COALESCE((SELECT MIN(id) FROM audit_log NOT INDEXED WHERE ts >= ? AND ts <= ?), 9223372036854775807))
		SELECT (SELECT COUNT(*) FROM audit_log NOT INDEXED WHERE id <= last.id), last.id, (SELECT row_hash FROM audit_log NOT INDEXED WHERE id = last.id) FROM last`,
		cutoff.UTC(), cutoff.UTC(), time.Now().UTC()).Scan(&p.count, &id, &rowHash)
	if err != nil {
		return p, err
	}
	p.lastID, p.lastHash = id.Int64, rowHash.String
	b, err := r.audit.newestBridge(ctx, snap)
	if err != nil {
		return p, err
	}
	// Versions up to 0.5 left gaps below their last bridge. They stay covered
	// by it until a run removes everything up to there.
	if p.count > 0 && b != nil && !b.signed && p.lastID < b.lastID {
		slog.Info("audit retention waits until it can remove everything below the last unsigned bridge", "up_to", b.lastID)
		return prunable{}, nil
	}
	return p, nil
}

// ErrRetentionRunning is returned by Run while another run is going on.
var ErrRetentionRunning = errors.New("a retention run is already going on")

// plan is what a run does, all read from one snapshot of the log.
type plan struct {
	old     prunable
	notes   []string
	archive []byte // NDJSON of the entries to remove, in the archive modes
	// leftover is the last entry an interrupted run recorded as removed but
	// didn't remove, 0 if there is none.
	leftover int64
}

func (r *Retention) plan(ctx context.Context, cfg RetentionConfig, cutoff time.Time) (p plan, err error) {
	err = r.audit.withSnapshot(ctx, func(snap logSnapshot) error {
		rep, err := r.audit.verify(ctx, snap)
		if err != nil {
			return err
		}
		if p.old, err = r.prunable(ctx, snap, cutoff); err != nil {
			return err
		}
		if p.old.count == 0 {
			// In a broken log those entries may be what broke it.
			if rep.Broken == 0 {
				b, err := r.audit.newestBridge(ctx, snap)
				if err != nil {
					return err
				}
				if b != nil && b.signed {
					p.leftover = b.lastID
				}
			}
			return nil
		}
		if p.notes, err = r.notes(ctx, snap, rep, p.old.lastID); err != nil {
			return err
		}
		if cfg.Mode == "archive_local" || cfg.Mode == "archive_target" {
			if p.archive, err = readArchive(ctx, snap, p.old); err != nil {
				return fmt.Errorf("archive: %w", err)
			}
		}
		return nil
	})
	return p, err
}

// notes returns what the new bridge has to say, so that removing the
// entries up to lastID doesn't remove evidence: the notes of the signed
// entries among them and a break anywhere in the log. Where the break is
// doesn't matter, as whoever tampers with the log can place one.
func (r *Retention) notes(ctx context.Context, snap logSnapshot, rep *VerifyReport, lastID int64) ([]string, error) {
	out, err := r.audit.notesUpTo(ctx, snap, lastID)
	if err != nil {
		return nil, err
	}
	if rep.Broken > 0 {
		slog.Warn("audit retention removes entries from a broken chain", "reason", rep.BreakReason, "up_to", lastID)
		out = addNote(out, "Retention removed entries on "+time.Now().UTC().Format(time.DateOnly)+brokenNote+rep.BreakReason+".")
	}
	if len(out) > maxNotes {
		out = append(out[:maxNotes-1], droppedNote)
	}
	return out, nil
}

func (r *Retention) remove(ctx context.Context, lastID int64) error {
	if err := db.DeleteBatched(context.WithoutCancel(ctx), r.db, "audit_log", "id <= ? ORDER BY id", lastID); err != nil {
		return fmt.Errorf("prune: %w", err)
	}
	return nil
}

// Run executes the retention policy once. Safe to call manually (via
// the /audit/retention/run endpoint) or from the daily ticker.
//
// Flow:
//  1. `forever` — no-op.
//  2. `days` — write a chain-bridge entry that names the last entry to
//     go, then remove everything up to it (see prunable).
//  3. `archive_local` / `archive_target` — write those entries as NDJSON
//     to the target first, then continue as in (2).
func (r *Retention) Run(ctx context.Context) (*RetentionResult, error) {
	// An older range or bridge written after a newer one would tear the chain.
	if !r.running.TryLock() {
		return nil, ErrRetentionRunning
	}
	defer r.running.Unlock()
	cfg := r.Config()
	start := time.Now()
	res := &RetentionResult{Mode: cfg.Mode}
	if cfg.Mode == "forever" || cfg.Mode == "" {
		return res, nil
	}
	if cfg.Days <= 0 {
		return res, errors.New("retention days not set")
	}
	cutoff := time.Now().AddDate(0, 0, -cfg.Days)
	res.CutoffAt = cutoff

	p, err := r.plan(ctx, cfg, cutoff)
	if err != nil {
		return nil, err
	}
	old := p.old
	if old.count == 0 {
		if p.leftover > 0 {
			if err := r.remove(ctx, p.leftover); err != nil {
				return nil, err
			}
		}
		res.DurationMS = time.Since(start).Milliseconds()
		return res, nil
	}

	// Archive first (if configured). We don't prune if archive fails —
	// the operator sees the error and can fix credentials / disk space.
	if cfg.Mode == "archive_local" || cfg.Mode == "archive_target" {
		path, err := r.archive(ctx, cfg, old, p.archive)
		if err != nil {
			return nil, fmt.Errorf("archive: %w", err)
		}
		res.ArchivePath = path
		res.Archived = true
	}

	details := map[string]any{
		"pruned_count":         old.count,
		"last_pruned_row_id":   old.lastID,
		"last_pruned_row_hash": old.lastHash,
		"cutoff_at":            cutoff.UTC().Format(time.RFC3339),
		"mode":                 cfg.Mode,
	}
	if len(p.notes) > 0 {
		details["notes"] = p.notes
	}
	if res.Archived {
		details["archive_path"] = res.ArchivePath
	}
	// Without the bridge the removed entries would look like tampering.
	if err := r.audit.WriteErr(ctx, "", ActionChainBridge, "audit_log", details); err != nil {
		return nil, fmt.Errorf("chain bridge: %w", err)
	}

	// Capture the bridge row id for the response.
	_ = r.db.QueryRowContext(ctx,
		`SELECT id FROM audit_log WHERE action = ? ORDER BY id DESC LIMIT 1`,
		ActionChainBridge).Scan(&res.BridgeRowID)

	if err := r.remove(ctx, old.lastID); err != nil {
		return nil, err
	}
	res.Pruned = old.count
	res.DurationMS = time.Since(start).Milliseconds()
	return res, nil
}

// readArchive returns the entries of old as NDJSON.
func readArchive(ctx context.Context, snap logSnapshot, old prunable) ([]byte, error) {
	rows, err := snap.QueryContext(ctx, `
		SELECT id, ts, user_id, action, target, details, prev_hash, row_hash
		  FROM audit_log NOT INDEXED
		 WHERE id <= ?
		 ORDER BY id ASC`, old.lastID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var buf bytes.Buffer
	w := bufio.NewWriter(&buf)
	enc := json.NewEncoder(w)
	written := 0
	for rows.Next() {
		var (
			id                                int64
			ts                                time.Time
			userID, target, details, pHash, rHash sql.NullString
			action                            string
		)
		if err := rows.Scan(&id, &ts, &userID, &action, &target, &details, &pHash, &rHash); err != nil {
			return nil, err
		}
		row := map[string]any{
			"id":        id,
			"ts":        ts.UTC().Format(time.RFC3339Nano),
			"user_id":   nullStr(userID),
			"action":    action,
			"target":    nullStr(target),
			"details":   nullStr(details),
			"prev_hash": nullStr(pHash),
			"row_hash":  nullStr(rHash),
		}
		if err := enc.Encode(row); err != nil {
			return nil, err
		}
		written++
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := w.Flush(); err != nil {
		return nil, err
	}
	if written != old.count {
		return nil, fmt.Errorf("read %d of %d entries", written, old.count)
	}
	return buf.Bytes(), nil
}

// archive writes content to the configured destination. Returns the written
// path (local) or remote object key.
func (r *Retention) archive(ctx context.Context, cfg RetentionConfig, old prunable, content []byte) (string, error) {
	name := fmt.Sprintf("audit-archive-%s-%d.ndjson", time.Now().UTC().Format("20060102-150405"), old.lastID)
	switch cfg.Mode {
	case "archive_local":
		dir := cfg.LocalDir
		if dir == "" {
			dir = r.DefaultLocalDir()
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", err
		}
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, content, 0o600); err != nil {
			return "", err
		}
		return path, nil
	case "archive_target":
		if r.targets == nil || cfg.TargetID == 0 {
			return "", errors.New("archive_target mode: no target_id configured or targets service unavailable")
		}
		if err := r.targets.WriteFile(ctx, cfg.TargetID, name, bytes.NewReader(content)); err != nil {
			return "", fmt.Errorf("write to target: %w", err)
		}
		return name, nil
	}
	return "", fmt.Errorf("unknown archive mode %q", cfg.Mode)
}

// SaveConfig persists new retention settings in one atomic write
// through the settings store. Validation is strict — an invalid mode
// will refuse the save.
func SaveConfig(ctx context.Context, setter func(ctx context.Context, key, value string) error, cfg RetentionConfig) error {
	switch cfg.Mode {
	case "forever", "days", "archive_local", "archive_target":
	case "":
		cfg.Mode = "forever"
	default:
		return fmt.Errorf("invalid retention mode %q", cfg.Mode)
	}
	if cfg.Mode != "forever" && cfg.Days < 1 {
		return errors.New("retention days must be >= 1 when mode is not 'forever'")
	}
	if cfg.Mode == "archive_target" && cfg.TargetID <= 0 {
		return errors.New("archive_target mode requires a target_id")
	}
	if err := setter(ctx, RetentionModeKey, cfg.Mode); err != nil {
		return err
	}
	if err := setter(ctx, RetentionDaysKey, strconv.Itoa(cfg.Days)); err != nil {
		return err
	}
	if err := setter(ctx, RetentionTargetKey, strconv.FormatInt(cfg.TargetID, 10)); err != nil {
		return err
	}
	if err := setter(ctx, RetentionLocalDir, cfg.LocalDir); err != nil {
		return err
	}
	return nil
}
