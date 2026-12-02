package stacks

import (
	"context"
	"database/sql"
)

// SwarmServiceState is what Dockmesh last set for one service of a stack
// on a cluster. Replicas is nil when Dockmesh recorded no count; KeptHash
// is the spec hash of a running spec kept after an outside change.
type SwarmServiceState struct {
	Service  string
	Replicas *uint64
	KeptHash string
}

// SwarmServiceStates returns the recorded state of the stack's services on
// cluster clusterID by service name. Rows of another cluster are left out.
func (s *DeploymentStore) SwarmServiceStates(ctx context.Context, stack, clusterID string) (map[string]SwarmServiceState, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT service, replicas, kept_hash FROM swarm_service_state
		 WHERE stack_name = ? AND cluster_id = ?`, stack, clusterID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]SwarmServiceState{}
	for rows.Next() {
		var (
			st SwarmServiceState
			n  sql.NullInt64
		)
		if err := rows.Scan(&st.Service, &n, &st.KeptHash); err != nil {
			return nil, err
		}
		if n.Valid && n.Int64 >= 0 {
			v := uint64(n.Int64)
			st.Replicas = &v
		}
		out[st.Service] = st
	}
	return out, rows.Err()
}

// SetSwarmReplicas records the replica count Dockmesh deployed or scaled a
// service to; nil records that it set none (a global service).
func (s *DeploymentStore) SetSwarmReplicas(ctx context.Context, stack, clusterID, service string, replicas *uint64) error {
	var n any
	if replicas != nil {
		n = int64(*replicas)
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO swarm_service_state (stack_name, service, cluster_id, replicas, updated_at)
		VALUES (?, ?, ?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(stack_name, service) DO UPDATE SET
			cluster_id = excluded.cluster_id,
			replicas   = excluded.replicas,
			updated_at = CURRENT_TIMESTAMP`,
		stack, service, clusterID, n)
	return err
}

// SetSwarmDeployed records a deploy of a service: its replica count, and
// no kept hash, since the service now runs what Dockmesh wrote.
func (s *DeploymentStore) SetSwarmDeployed(ctx context.Context, stack, clusterID, service string, replicas *uint64) error {
	var n any
	if replicas != nil {
		n = int64(*replicas)
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO swarm_service_state (stack_name, service, cluster_id, replicas, kept_hash, updated_at)
		VALUES (?, ?, ?, ?, '', CURRENT_TIMESTAMP)
		ON CONFLICT(stack_name, service) DO UPDATE SET
			cluster_id = excluded.cluster_id,
			replicas   = excluded.replicas,
			kept_hash  = '',
			updated_at = CURRENT_TIMESTAMP`,
		stack, service, clusterID, n)
	return err
}

// KeepSwarmLive records that the running spec of a service, with the
// given spec hash and replica count, is kept as it is.
func (s *DeploymentStore) KeepSwarmLive(ctx context.Context, stack, clusterID, service, hash string, replicas *uint64) error {
	var n any
	if replicas != nil {
		n = int64(*replicas)
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO swarm_service_state (stack_name, service, cluster_id, replicas, kept_hash, updated_at)
		VALUES (?, ?, ?, ?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(stack_name, service) DO UPDATE SET
			cluster_id = excluded.cluster_id,
			replicas   = excluded.replicas,
			kept_hash  = excluded.kept_hash,
			updated_at = CURRENT_TIMESTAMP`,
		stack, service, clusterID, n, hash)
	return err
}
