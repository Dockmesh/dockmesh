// Package audit records who did what when, in a hash chain signed with a
// key outside the database. That makes the log tamper-evident, not
// tamper-proof: whoever can read the key file can rebuild the chain, and
// removing the newest entries shows only while the server runs or against
// a copy kept elsewhere, such as the webhook's receiver.
package audit

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Action constants so callers don't fat-finger strings.
const (
	ActionLogin                  = "auth.login"
	ActionLoginFailed            = "auth.login_failed"
	ActionLoginBlocked           = "auth.lockout"
	ActionLogout                 = "auth.logout"
	ActionRefresh                = "auth.refresh"
	ActionSAMLRekey              = "auth.saml_rekey"
	ActionSAMLRekeyEnd           = "auth.saml_rekey_end"
	ActionSSORekey               = "auth.sso_rekey"
	ActionSSORekeyEnd            = "auth.sso_rekey_end"
	ActionUserCreate             = "user.create"
	ActionUserUpdate             = "user.update"
	ActionUserDelete             = "user.delete"
	ActionUserPassword           = "user.password"
	ActionRoleCreate             = "role.create"
	ActionRoleUpdate             = "role.update"
	ActionRoleDelete             = "role.delete"
	ActionAssignmentAdd          = "assignment.add"
	ActionAssignmentRemove       = "assignment.remove"
	ActionAPITokenCreate         = "api_token.create"
	ActionAPITokenRevoke         = "api_token.revoke"
	ActionStackCreate            = "stack.create"
	ActionStackUpdate            = "stack.update"
	ActionStackForceSave         = "stack.force_save"
	ActionStackDelete            = "stack.delete"
	ActionBackupJobCreate        = "backup.job_create"
	ActionBackupJobUpdate        = "backup.job_update"
	ActionBackupJobDelete        = "backup.job_delete"
	ActionBackupTargetCreate     = "backup.target_create"
	ActionBackupTargetUpdate     = "backup.target_update"
	ActionBackupTargetDelete     = "backup.target_delete"
	ActionAgentCreate            = "agent.create"
	ActionAgentDelete            = "agent.delete"
	ActionAgentUpgrade           = "agent.upgrade"
	ActionHostComposeEngine      = "host.compose_engine"
	ActionHostComposeEngineCheck = "host.compose_engine_check"
	ActionHostDrain              = "host.drain"
	ActionHostDrainAbort         = "host.drain_abort"
	ActionClusterCreate          = "cluster.create"
	ActionClusterDelete          = "cluster.delete"
	ActionClusterLink            = "cluster.member_link"
	ActionClusterUnlink          = "cluster.member_unlink"
	// ActionClusterNodeAvailability: someone set a Swarm node to active,
	// pause or drain.
	ActionClusterNodeAvailability = "cluster.node_availability"
	// ActionClusterNodeJoin: a host joined a Swarm as a worker through
	// Dockmesh. The details never hold the join token.
	ActionClusterNodeJoin = "cluster.node_join"
	// ActionClusterNodeRemove: a worker was taken out of a Swarm through
	// Dockmesh (drained, left, removed from the node list).
	ActionClusterNodeRemove = "cluster.node_remove"
	// ActionClusterJoinTokensRotate: someone replaced a Swarm's join
	// tokens. The details never hold a token.
	ActionClusterJoinTokensRotate = "cluster.join_tokens_rotate" //nolint:gosec // G101: an audit action name
	// ActionClusterConfigRead: someone was shown the content of a Swarm
	// config.
	ActionClusterConfigRead = "cluster.config_read"
	// ActionClusterSecretRemove and ActionClusterConfigRemove: Dockmesh
	// removed a Swarm secret or config it had created; the reason says why
	// (unused version, stack delete). The details never hold a value.
	ActionClusterSecretRemove = "cluster.secret_remove" //nolint:gosec // G101: an audit action name
	ActionClusterConfigRemove = "cluster.config_remove"
	// Secrets and configs created on a cluster's page: created, pushed
	// into the Swarm again, or copied to another cluster. The details
	// never hold a value or a secret's size.
	ActionClusterSecretCreate = "cluster.secret_create" //nolint:gosec // G101: an audit action name
	ActionClusterConfigCreate = "cluster.config_create"
	ActionClusterSecretPush   = "cluster.secret_push" //nolint:gosec // G101: an audit action name
	ActionClusterConfigPush   = "cluster.config_push"
	ActionClusterObjectCopy   = "cluster.object_copy"
	// ActionClusterSecretRotate and ActionClusterConfigRotate: a new
	// version of a secret or config of the cluster page, or a retry that
	// switched the services still on an older one.
	ActionClusterSecretRotate = "cluster.secret_rotate" //nolint:gosec // G101: an audit action name
	ActionClusterConfigRotate = "cluster.config_rotate"
	ActionStackDeploy         = "stack.deploy"
	ActionStackStop           = "stack.stop"
	ActionStackAdopt          = "stack.adopt"
	// ActionStackAdoptPreview: someone read a running project's files from
	// its folder on the server's host.
	ActionStackAdoptPreview = "stack.adopt_preview"
	// ActionRedeployResolved: a crash interrupted a redeploy and the server
	// finished or undid it.
	ActionRedeployResolved = "stack.redeploy_resolved"
	ActionStackKeepLive    = "stack.keep_live"
	// ActionStackHostRecorded: a stack without a recorded host got the one
	// host its Dockmesh containers run on.
	ActionStackHostRecorded = "stack.host_recorded"
	// ActionStackEnvUnchecked: the start-up check of the .env readings
	// failed, so every stack keeps the legacy reading.
	ActionStackEnvUnchecked = "stack.env_readings_unchecked"
	// ActionProxyImageUpdate and ActionProxyImageRollback: the proxy
	// moved to an image of the channel manifest, or went back after the
	// new one failed its check.
	ActionProxyImageUpdate   = "proxy.image_update"
	ActionProxyImageRollback = "proxy.image_rollback"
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
	keyPath     string
	prom        PromRecorder
	webhook     WebhookDispatcher

	mu          sync.Mutex
	key         *chainKey
	lastID      int64
	lastRowHash string
	// failedWrites counts the entries lost since the start.
	failedWrites int

	denials denials
	logins  logins
}

// SetProm attaches a prom recorder after construction. Idempotent;
// nil clears the hook.
func (s *Service) SetProm(p PromRecorder) { s.prom = p }

// SetWebhook attaches a webhook dispatcher. Safe to call even before
// the dispatcher's own goroutine is started — Dispatch is non-blocking.
func (s *Service) SetWebhook(w WebhookDispatcher) { s.webhook = w }

// NewService wires the DB. Call EnsureGenesis before the first Write. The
// key that signs entries is kept next to the genesis file unless SetKeyPath
// names another place.
func NewService(db *sql.DB, genesisPath string) *Service {
	return &Service{
		db:          db,
		genesisPath: genesisPath,
		keyPath:     defaultKeyPath(genesisPath),
		denials:     newDenials(),
		logins:      newLogins(),
	}
}

func defaultKeyPath(genesisPath string) string {
	if genesisPath == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(genesisPath), KeyFile)
}

// SetKeyPath sets the file of the key that signs entries. Call it before
// EnsureGenesis.
func (s *Service) SetKeyPath(path string) { s.keyPath = path }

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

	row, err := s.insert(ctx, chainRow{userID: userID, action: action, target: target, details: detailStr})
	if err != nil {
		s.failedWrites++
		slog.Warn("audit write failed", "err", err, "action", action)
		return err
	}
	if s.prom != nil {
		s.prom.IncAuditEntry(action)
	}
	if s.webhook != nil {
		// Non-blocking dispatch — the Webhook struct handles
		// queueing + retry + backoff; we only feed it structured data.
		s.webhook.Dispatch(WebhookEntry{
			ID:      row.id,
			TS:      row.ts,
			UserID:  userID,
			Action:  action,
			Target:  target,
			Details: detailStr,
			RowHash: s.lastRowHash,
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
	// NOT INDEXED for the same reason as in Verify: the list must show the
	// entries the check looked at.
	query := `SELECT a.id, a.ts, a.user_id, COALESCE(u.username, ''), a.action, a.target, a.details, a.prev_hash, a.row_hash
		FROM audit_log a NOT INDEXED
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
