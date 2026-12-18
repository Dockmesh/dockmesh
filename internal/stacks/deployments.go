package stacks

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Deployment tracks which host a stack is deployed on (P.7). The
// filesystem is still the source of truth for a stack's *content*
// (compose.yaml, .env); this table is purely the runtime-state pointer
// "stack X is deployed on host Y with status Z".
type Deployment struct {
	StackName  string    `json:"stack_name"`
	TargetKind string    `json:"target_kind"`
	TargetID   string    `json:"target_id"`
	TargetName string    `json:"target_name,omitempty"` // cluster name, populated at query time, not stored
	HostID     string    `json:"host_id"`
	HostName   string    `json:"host_name,omitempty"` // populated at query time, not stored
	Status     string    `json:"status"`              // deployed | stopped | migrating | delete_pending
	DeployedAt time.Time `json:"deployed_at"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// Target returns where the deployment deploys to.
func (d *Deployment) Target() Target { return Target{Kind: d.TargetKind, ID: d.TargetID} }

// Target kinds of a deployment.
const (
	TargetHost    = "host"
	TargetCluster = "cluster"
)

// Target is where a stack deploys to: a host or a Swarm cluster. The zero
// value means the stack has no target yet.
type Target struct {
	Kind string
	ID   string
}

// HostTarget is the target of a stack on host id.
func HostTarget(id string) Target { return Target{Kind: TargetHost, ID: id} }

// ErrClusterTarget is returned where only a host target can be handled.
var ErrClusterTarget = errors.New("stack targets a Swarm cluster; this operation supports host targets only")

// DeploymentDeletePending marks a stack whose delete waits for its offline
// agent host. The next deploy replaces the status and so cancels the delete.
const DeploymentDeletePending = "delete_pending"

// DeploymentStore provides CRUD for the stack_deployments table.
// Kept separate from Manager so the filesystem-only Manager doesn't
// grow a database dependency.
type DeploymentStore struct {
	db *sql.DB
}

func NewDeploymentStore(db *sql.DB) *DeploymentStore {
	return &DeploymentStore{db: db}
}

// Set upserts a deployment row. Used by DeployStack (status=deployed)
// and StopStack (status=stopped).
func (s *DeploymentStore) Set(ctx context.Context, stackName, hostID, status string) error {
	return s.withoutUnrecorded(ctx, stackName, `
		INSERT INTO stack_deployments (stack_name, target_kind, target_id, host_id, status, deployed_at, updated_at)
		VALUES (?, 'host', ?, ?, ?, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)
		ON CONFLICT(stack_name) DO UPDATE SET
			target_kind = excluded.target_kind,
			target_id   = excluded.target_id,
			host_id     = excluded.host_id,
			status      = excluded.status,
			deployed_at = CASE WHEN excluded.status = 'deployed' THEN CURRENT_TIMESTAMP ELSE stack_deployments.deployed_at END,
			updated_at  = CURRENT_TIMESTAMP`,
		stackName, hostID, hostID, status)
}

// SetCluster upserts the deployment row of a stack on Swarm cluster id.
func (s *DeploymentStore) SetCluster(ctx context.Context, stackName, clusterID, status string) error {
	return s.withoutUnrecorded(ctx, stackName, `
		INSERT INTO stack_deployments (stack_name, target_kind, target_id, host_id, status, deployed_at, updated_at)
		VALUES (?, 'cluster', ?, '', ?, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)
		ON CONFLICT(stack_name) DO UPDATE SET
			target_kind = excluded.target_kind,
			target_id   = excluded.target_id,
			host_id     = excluded.host_id,
			status      = excluded.status,
			deployed_at = CASE WHEN excluded.status = 'deployed' THEN CURRENT_TIMESTAMP ELSE stack_deployments.deployed_at END,
			updated_at  = CURRENT_TIMESTAMP`,
		stackName, clusterID, status)
}

// insertDeployed records a deployment on the host the stack was created
// for, unless the stack has one by now.
func (s *DeploymentStore) insertDeployed(ctx context.Context, stackName, hostID string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO stack_deployments (stack_name, target_kind, target_id, host_id, status, deployed_at, updated_at)
		SELECT ?, 'host', ?, ?, 'deployed', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP
		WHERE EXISTS (SELECT 1 FROM stack_targets WHERE stack_name = ? AND host_id = ?)
		ON CONFLICT(stack_name) DO NOTHING`,
		stackName, hostID, hostID, stackName, hostID)
	return err
}

// MarkDeletePending sets a stack's status to DeploymentDeletePending if it
// is still deployed on hostID, and reports whether it did. stop records
// whether the delete stops the containers first.
func (s *DeploymentStore) MarkDeletePending(ctx context.Context, stackName, hostID string, stop bool) (bool, error) {
	res, err := s.db.ExecContext(ctx, `
		UPDATE stack_deployments SET status = ?, delete_stop = ?, updated_at = CURRENT_TIMESTAMP
		 WHERE stack_name = ? AND target_kind = 'host' AND target_id = ?`, DeploymentDeletePending, stop, stackName, hostID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// DeleteStops reports whether the pending delete of a stack stops its
// containers first.
func (s *DeploymentStore) DeleteStops(ctx context.Context, stackName string) (bool, error) {
	var stop bool
	err := s.db.QueryRowContext(ctx, `SELECT delete_stop FROM stack_deployments WHERE stack_name = ?`, stackName).Scan(&stop)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return stop, err
}

// Delete removes a deployment row and what was recorded for the stack's
// Swarm services. Called by DeleteStack.
func (s *DeploymentStore) Delete(ctx context.Context, stackName string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM swarm_service_state WHERE stack_name = ?`, stackName); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM stack_deployments WHERE stack_name = ?`, stackName)
	return err
}

// Get returns the deployment for a single stack, or nil if none.
func (s *DeploymentStore) Get(ctx context.Context, stackName string) (*Deployment, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT stack_name, target_kind, target_id, host_id, status, deployed_at, updated_at
		FROM stack_deployments WHERE stack_name = ?`, stackName)
	d, err := scanDeployment(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return d, err
}

// All returns every deployment row keyed by stack name.
func (s *DeploymentStore) All(ctx context.Context) (map[string]*Deployment, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT stack_name, target_kind, target_id, host_id, status, deployed_at, updated_at
		FROM stack_deployments ORDER BY stack_name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]*Deployment)
	for rows.Next() {
		d, err := scanDeployment(rows)
		if err != nil {
			return nil, err
		}
		out[d.StackName] = d
	}
	return out, rows.Err()
}

// ByHost returns the deployments that target a given host.
func (s *DeploymentStore) ByHost(ctx context.Context, hostID string) ([]*Deployment, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT stack_name, target_kind, target_id, host_id, status, deployed_at, updated_at
		FROM stack_deployments WHERE target_kind = 'host' AND target_id = ? ORDER BY stack_name`, hostID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Deployment
	for rows.Next() {
		d, err := scanDeployment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

type deploymentScanner interface {
	Scan(dest ...any) error
}

func scanDeployment(r deploymentScanner) (*Deployment, error) {
	var d Deployment
	if err := r.Scan(&d.StackName, &d.TargetKind, &d.TargetID, &d.HostID, &d.Status, &d.DeployedAt, &d.UpdatedAt); err != nil {
		return nil, err
	}
	return &d, nil
}

// SetTarget records the host a stack was created for. Scope checks use it
// while the stack has no deployment row.
func (s *DeploymentStore) SetTarget(ctx context.Context, stackName, hostID, createdBy string) error {
	return s.withoutUnrecorded(ctx, stackName, `
		INSERT INTO stack_targets (stack_name, host_id, created_by) VALUES (?, ?, ?)
		ON CONFLICT(stack_name) DO UPDATE SET host_id = excluded.host_id, created_by = excluded.created_by`,
		stackName, hostID, createdBy)
}

// withoutUnrecorded runs query and takes the stack off the list of stacks
// from before the upgrade, in one transaction: a stack created or deleted
// under that name is a new one, whose host its old containers don't decide,
// and one with a deployment row has a host.
func (s *DeploymentStore) withoutUnrecorded(ctx context.Context, stackName, query string, args ...any) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, query, args...); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM stack_host_unrecorded WHERE stack = ?`, stackName); err != nil {
		return err
	}
	return tx.Commit()
}

// Target returns the host a stack was created for, "" when none was given.
func (s *DeploymentStore) Target(ctx context.Context, stackName string) (string, error) {
	var hostID string
	err := s.db.QueryRowContext(ctx, `SELECT host_id FROM stack_targets WHERE stack_name = ?`, stackName).Scan(&hostID)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return hostID, err
}

// Targets returns every recorded target host keyed by stack name.
func (s *DeploymentStore) Targets(ctx context.Context) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT stack_name, host_id FROM stack_targets`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var name, hostID string
		if err := rows.Scan(&name, &hostID); err != nil {
			return nil, err
		}
		out[name] = hostID
	}
	return out, rows.Err()
}

// DeleteTarget forgets the target host of a removed stack.
func (s *DeploymentStore) DeleteTarget(ctx context.Context, stackName string) error {
	return s.withoutUnrecorded(ctx, stackName, `DELETE FROM stack_targets WHERE stack_name = ?`, stackName)
}

// TargetOf returns the target scope checks use for a stack: its deployment
// target, or the host it was created for while it is not deployed. The
// zero Target when it has neither.
func (s *DeploymentStore) TargetOf(ctx context.Context, stackName string) (Target, error) {
	d, err := s.Get(ctx, stackName)
	if err != nil {
		return Target{}, err
	}
	if d != nil && d.TargetID != "" {
		return d.Target(), nil
	}
	hostID, err := s.Target(ctx, stackName)
	if err != nil || hostID == "" {
		return Target{}, err
	}
	return HostTarget(hostID), nil
}

// HostOf is TargetOf for code that only handles host targets: the host id,
// "" without a target, ErrClusterTarget for a stack on a Swarm cluster.
func (s *DeploymentStore) HostOf(ctx context.Context, stackName string) (string, error) {
	t, err := s.TargetOf(ctx, stackName)
	if err != nil {
		return "", err
	}
	if t.Kind == TargetCluster {
		return "", ErrClusterTarget
	}
	return t.ID, nil
}
