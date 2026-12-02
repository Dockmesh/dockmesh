// Package audit records who did what when. Phase 2 adds a SHA-256 hash
// chain per concept §15.10 so tampering with the DB is detectable — but
// note the doc is explicit: this is tamper-EVIDENT, not tamper-PROOF.
// Real compliance requires exporting the genesis hash to an external
// SIEM/Vault.
package audit

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Action constants so callers don't fat-finger strings.
const (
	ActionLogin              = "auth.login"
	ActionLoginFailed        = "auth.login_failed"
	ActionLoginBlocked       = "auth.lockout"
	ActionLogout             = "auth.logout"
	ActionRefresh            = "auth.refresh"
	ActionSAMLRekey          = "auth.saml_rekey"
	ActionSAMLRekeyEnd       = "auth.saml_rekey_end"
	ActionSSORekey           = "auth.sso_rekey"
	ActionSSORekeyEnd        = "auth.sso_rekey_end"
	ActionUserCreate         = "user.create"
	ActionUserUpdate         = "user.update"
	ActionUserDelete         = "user.delete"
	ActionUserPassword       = "user.password"
	ActionRoleCreate         = "role.create"
	ActionRoleUpdate         = "role.update"
	ActionRoleDelete         = "role.delete"
	ActionAssignmentAdd      = "assignment.add"
	ActionAssignmentRemove   = "assignment.remove"
	ActionAPITokenCreate     = "api_token.create"
	ActionAPITokenRevoke     = "api_token.revoke"
	ActionStackCreate        = "stack.create"
	ActionStackUpdate        = "stack.update"
	ActionStackForceSave     = "stack.force_save"
	ActionStackDelete        = "stack.delete"
	ActionBackupJobCreate    = "backup.job_create"
	ActionBackupJobUpdate    = "backup.job_update"
	ActionBackupJobDelete    = "backup.job_delete"
	ActionBackupTargetCreate = "backup.target_create"
	ActionBackupTargetUpdate = "backup.target_update"
	ActionBackupTargetDelete = "backup.target_delete"
	ActionAgentCreate        = "agent.create"
	ActionAgentDelete        = "agent.delete"
	ActionAgentUpgrade       = "agent.upgrade"
	ActionHostDrain          = "host.drain"
	ActionHostDrainAbort     = "host.drain_abort"
	ActionClusterCreate      = "cluster.create"
	ActionClusterDelete      = "cluster.delete"
	ActionClusterLink        = "cluster.member_link"
	ActionClusterUnlink      = "cluster.member_unlink"
	ActionStackDeploy        = "stack.deploy"
	ActionStackStop          = "stack.stop"
	ActionStackAdopt         = "stack.adopt"
	ActionStackKeepLive      = "stack.keep_live"
	ActionContainerStart     = "container.start"
	ActionContainerStop      = "container.stop"
	ActionContainerKill      = "container.restart"
	ActionContainerRm        = "container.remove"
	ActionContainerUpdate    = "container.update"
	ActionContainerRollback  = "container.rollback"
	ActionContainerBrowse    = "container.browse"
	ActionContainerReadFile  = "container.read_file"
	ActionContainerWriteFile = "container.write_file"
	ActionContainerRmFile    = "container.delete_file"
	ActionContainerExecStart = "container.exec_start"
	ActionContainerExecEnd   = "container.exec_end"
	ActionImagePull          = "image.pull"
	ActionImageRemove        = "image.remove"
	ActionImagePrune         = "image.prune"
	ActionImageScan          = "image.scan"
	ActionNetworkCreate      = "network.create"
	ActionNetworkRemove      = "network.remove"
	ActionVolumeCreate       = "volume.create"
	ActionVolumeRemove       = "volume.remove"
	ActionVolumePrune        = "volume.prune"
	ActionVolumeBrowse       = "volume.browse"
	ActionVolumeReadFile     = "volume.read_file"
	ActionGenesis            = "audit.genesis"
	ActionBackupDownload     = "backup.download"
	ActionBackupKeyExport    = "backup.key_export"
	ActionBackupJobRepaired  = "backup.job_repaired"
	ActionBackupRun          = "backup.run"
	ActionBackupRestore      = "backup.restore"
	ActionBackupRunRemove    = "backup.run_remove"

	// Outcomes of a server update, written from the root updater's result.
	ActionUpdateApplied    = "system.update_applied"
	ActionUpdateRefused    = "system.update_refused"
	ActionUpdateRolledBack = "system.update_rolled_back"
	ActionUpdateFailed     = "system.update_failed"

	// ActionScopeDenied is logged when none of the caller's assignments
	// allows the request on the resource it acts on.
	ActionScopeDenied = "auth.scope_denied"
)

// Swarm node identity proofs and the root CA they are checked against.
const (
	ActionClusterNodeVerified   = "cluster.node_verified"
	ActionClusterNodeUnverified = "cluster.node_unverified"
	ActionClusterTrustRoot      = "cluster.trust_root"
)

// Writes of a Swarm stack deploy, one entry per service and network.
const (
	ActionSwarmServiceCreate   = "cluster.service_create"
	ActionSwarmServiceUpdate   = "cluster.service_update"
	ActionSwarmServiceRollback = "cluster.service_rollback"
	ActionSwarmServiceResume   = "cluster.service_resume"
	ActionSwarmServiceRemove   = "cluster.service_remove"
	ActionSwarmNetworkCreate   = "cluster.network_create"
	ActionSwarmNetworkRemove   = "cluster.network_remove"
)

type Entry struct {
	ID       int64     `json:"id"`
	TS       time.Time `json:"ts"`
	UserID   string    `json:"user_id,omitempty"`
	Username string    `json:"username,omitempty"`
	Action   string    `json:"action"`
	Category string    `json:"category"`
	Target   string    `json:"target,omitempty"`
	Details  string    `json:"details,omitempty"`
	PrevHash string    `json:"prev_hash,omitempty"`
	RowHash  string    `json:"row_hash,omitempty"`
}

// PromRecorder is the audit-side hook into the prometheus collector.
// Interface-typed so the audit package doesn't import internal/metrics
// and create a cycle; main() wires a concrete one at startup.
type PromRecorder interface {
	IncAuditEntry(action string)
}

// WebhookDispatcher is the hook into the audit webhook (P.11.14).
// Decoupled via interface so the core Service doesn't depend on the
// webhook goroutine plumbing at construction time.
type WebhookDispatcher interface {
	Dispatch(entry WebhookEntry)
}

type Service struct {
	db          *sql.DB
	genesisPath string
	prom        PromRecorder
	webhook     WebhookDispatcher

	mu          sync.Mutex
	lastRowHash string

	denials denials
	logins  logins
}

// SetProm attaches a prom recorder after construction. Idempotent;
// nil clears the hook.
func (s *Service) SetProm(p PromRecorder) { s.prom = p }

// SetWebhook attaches a webhook dispatcher. Safe to call even before
// the dispatcher's own goroutine is started — Dispatch is non-blocking.
func (s *Service) SetWebhook(w WebhookDispatcher) { s.webhook = w }

// NewService wires the DB and loads the genesis hash from disk. Callers
// should subsequently call EnsureGenesis to make sure the chain has a
// starting row.
func NewService(db *sql.DB, genesisPath string) *Service {
	return &Service{db: db, genesisPath: genesisPath, denials: newDenials(), logins: newLogins()}
}

// EnsureGenesis creates the genesis row and seeds lastRowHash. Safe to
// call repeatedly — it's idempotent.
func (s *Service) EnsureGenesis(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Prefer the latest hash that's already in the DB.
	var latest sql.NullString
	err := s.db.QueryRowContext(ctx,
		`SELECT row_hash FROM audit_log WHERE row_hash IS NOT NULL ORDER BY id DESC LIMIT 1`).
		Scan(&latest)
	switch {
	case err == nil && latest.Valid:
		s.lastRowHash = latest.String
		return nil
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return err
	}

	// No chained row yet — establish genesis.
	genesis, err := s.loadOrCreateGenesisHash()
	if err != nil {
		return err
	}

	// Insert genesis row. prev_hash is the root-of-trust; row_hash of the
	// genesis row equals hash(prev_hash || canonical fields).
	now := time.Now().UTC()
	canon := canonical(genesis, now.Format(time.RFC3339Nano), "", ActionGenesis, "", "")
	rowHash := sha256Hex(canon)

	_, err = s.db.ExecContext(ctx,
		`INSERT INTO audit_log (ts, user_id, action, target, details, prev_hash, row_hash)
		 VALUES (?, NULL, ?, NULL, NULL, ?, ?)`,
		now, ActionGenesis, genesis, rowHash)
	if err != nil {
		return fmt.Errorf("insert genesis: %w", err)
	}
	s.lastRowHash = rowHash
	slog.Warn("audit genesis established — save this hash externally for tamper verification",
		"genesis", genesis, "file", s.genesisPath)
	return nil
}

func (s *Service) loadOrCreateGenesisHash() (string, error) {
	if s.genesisPath == "" {
		return "", errors.New("genesis path not configured")
	}
	if b, err := os.ReadFile(s.genesisPath); err == nil {
		h := string(b)
		if len(h) >= 64 {
			return h[:64], nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	// Generate a new root-of-trust: hash("dockmesh-genesis-<install-ts>-<nonce>").
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	seed := fmt.Sprintf("dockmesh-genesis-%s-%s",
		time.Now().UTC().Format(time.RFC3339Nano),
		base64.RawStdEncoding.EncodeToString(nonce))
	genesis := sha256Hex(seed)

	if err := os.MkdirAll(filepath.Dir(s.genesisPath), 0o700); err != nil {
		return "", err
	}
	if err := os.WriteFile(s.genesisPath, []byte(genesis+"\n"), 0o400); err != nil {
		return "", err
	}
	return genesis, nil
}

// Write records a chained audit entry. Failures are logged but never
// block the caller.
func (s *Service) Write(ctx context.Context, userID, action, target string, details any) {
	_ = s.WriteErr(ctx, userID, action, target, details)
}

// WriteErr is Write for a caller that retries when the entry was not
// stored.
func (s *Service) WriteErr(ctx context.Context, userID, action, target string, details any) error {
	var detailStr string
	if details != nil {
		if b, err := json.Marshal(details); err == nil {
			detailStr = string(b)
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	prev := s.lastRowHash
	if prev == "" {
		// Should have been seeded by EnsureGenesis; fall back gracefully so
		// we never panic on a broken startup.
		prev = "uninitialized"
	}
	ts := time.Now().UTC()
	canon := canonical(prev, ts.Format(time.RFC3339Nano), userID, action, target, detailStr)
	rowHash := sha256Hex(canon)

	res, err := s.db.ExecContext(ctx,
		`INSERT INTO audit_log (ts, user_id, action, target, details, prev_hash, row_hash)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		ts, nullable(userID), action, nullable(target), nullable(detailStr), prev, rowHash)
	if err != nil {
		slog.Warn("audit write failed", "err", err, "action", action)
		return err
	}
	s.lastRowHash = rowHash
	if s.prom != nil {
		s.prom.IncAuditEntry(action)
	}
	if s.webhook != nil {
		// Non-blocking dispatch — the Webhook struct handles
		// queueing + retry + backoff; we only feed it structured data.
		id, _ := res.LastInsertId()
		s.webhook.Dispatch(WebhookEntry{
			ID:      id,
			TS:      ts,
			UserID:  userID,
			Action:  action,
			Target:  target,
			Details: detailStr,
			RowHash: rowHash,
		})
	}
	return nil
}

// List returns the most recent entries, newest first.
// ListFilter controls audit log filtering.
type ListFilter struct {
	Limit    int
	Action   string // filter by action prefix
	UserID   string // filter by user_id
	Category string // one of Categories; empty = all
}

func (s *Service) List(ctx context.Context, limit int) ([]Entry, error) {
	return s.ListFiltered(ctx, ListFilter{Limit: limit})
}

func (s *Service) ListFiltered(ctx context.Context, f ListFilter) ([]Entry, error) {
	if f.Limit <= 0 || f.Limit > 1000 {
		f.Limit = 100
	}
	query := `SELECT a.id, a.ts, a.user_id, COALESCE(u.username, ''), a.action, a.target, a.details, a.prev_hash, a.row_hash
		FROM audit_log a
		LEFT JOIN users u ON a.user_id = u.id
		WHERE 1=1`
	args := []any{}
	if f.Action != "" {
		query += ` AND a.action LIKE ?`
		args = append(args, f.Action+"%")
	}
	if f.UserID != "" {
		query += ` AND a.user_id = ?`
		args = append(args, f.UserID)
	}
	if f.Category != "" {
		// Unknown actions count as system, so system is everything not
		// listed under another category.
		var actions []string
		not := ""
		if f.Category == CategorySystem {
			not = "NOT "
			for _, c := range Categories {
				if c != CategorySystem {
					actions = append(actions, actionsIn(c)...)
				}
			}
		} else {
			actions = actionsIn(f.Category)
		}
		if len(actions) == 0 {
			actions = []string{""}
		}
		query += ` AND a.action ` + not + `IN (?` + strings.Repeat(`, ?`, len(actions)-1) + `)` //nolint:gosec // only placeholders; the actions are bound
		for _, a := range actions {
			args = append(args, a)
		}
	}
	// Order by ts DESC so chronologically backdated rows (e.g. imported
	// from another system, or test seed data) sort correctly. The hash
	// chain is verified separately by id-order, so this is a display-
	// only change and does not affect tamper-evidence semantics.
	query += ` ORDER BY a.ts DESC, a.id DESC LIMIT ?`
	args = append(args, f.Limit)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []Entry{}
	for rows.Next() {
		var e Entry
		var userID, username, target, details, prev, row sql.NullString
		if err := rows.Scan(&e.ID, &e.TS, &userID, &username, &e.Action, &target, &details, &prev, &row); err != nil {
			return nil, err
		}
		if userID.Valid {
			e.UserID = userID.String
		}
		if username.Valid {
			e.Username = username.String
		}
		if target.Valid {
			e.Target = target.String
		}
		if details.Valid {
			e.Details = details.String
		}
		if prev.Valid {
			e.PrevHash = prev.String
		}
		if row.Valid {
			e.RowHash = row.String
		}
		e.Category = Category(e.Action)
		out = append(out, e)
	}
	return out, rows.Err()
}

// VerifyReport summarises a chain verification run.
type VerifyReport struct {
	Verified    int      `json:"verified"`
	Broken      int      `json:"broken"`
	FirstBreak  int64    `json:"first_break,omitempty"`
	BreakReason string   `json:"break_reason,omitempty"`
	Genesis     string   `json:"genesis"`
	Warnings    []string `json:"warnings,omitempty"`
}

// Verify walks the chain from the genesis hash forward, recomputes each
// row_hash and stops at the first mismatch. Legacy rows from before the
// hash-chain migration (prev_hash IS NULL) are counted as warnings but
// not as breaks.
func (s *Service) Verify(ctx context.Context) (*VerifyReport, error) {
	genesis := ""
	if b, err := os.ReadFile(s.genesisPath); err == nil && len(b) >= 64 {
		genesis = string(b[:64])
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT id, ts, user_id, action, target, details, prev_hash, row_hash
		   FROM audit_log
		  ORDER BY id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	report := &VerifyReport{Genesis: genesis}
	var expectedPrev string
	for rows.Next() {
		var (
			id                      int64
			ts                      time.Time
			userID, target, details sql.NullString
			action                  string
			prevHash, rowHash       sql.NullString
		)
		if err := rows.Scan(&id, &ts, &userID, &action, &target, &details, &prevHash, &rowHash); err != nil {
			return nil, err
		}
		if !prevHash.Valid || !rowHash.Valid {
			report.Warnings = append(report.Warnings,
				fmt.Sprintf("row %d: legacy entry without chain", id))
			continue
		}
		// On the first chained row, expectedPrev is empty — accept the
		// stored prev_hash as the chain start and remember it as genesis
		// if the file is missing.
		if expectedPrev == "" {
			expectedPrev = prevHash.String
			if genesis == "" {
				report.Genesis = prevHash.String
			}
		}
		if prevHash.String != expectedPrev {
			report.Broken++
			if report.FirstBreak == 0 {
				report.FirstBreak = id
				report.BreakReason = fmt.Sprintf("row %d: prev_hash mismatch (expected %s)", id, expectedPrev[:12])
			}
			return report, nil
		}
		canon := canonical(prevHash.String, ts.UTC().Format(time.RFC3339Nano), nullStr(userID), action, nullStr(target), nullStr(details))
		want := sha256Hex(canon)
		if want != rowHash.String {
			report.Broken++
			if report.FirstBreak == 0 {
				report.FirstBreak = id
				report.BreakReason = fmt.Sprintf("row %d: row_hash mismatch", id)
			}
			return report, nil
		}
		expectedPrev = rowHash.String
		report.Verified++
	}
	return report, rows.Err()
}

// -----------------------------------------------------------------------------
// helpers
// -----------------------------------------------------------------------------

func canonical(prev, ts, userID, action, target, details string) string {
	return prev + "|" + ts + "|" + userID + "|" + action + "|" + target + "|" + details
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nullStr(n sql.NullString) string {
	if n.Valid {
		return n.String
	}
	return ""
}
