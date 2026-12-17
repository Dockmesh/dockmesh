package stacks

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
)

// ReplicaStore records the stacks adopted from the classic engine, whose
// services keep the number of containers they run.
type ReplicaStore struct{ db *sql.DB }

func NewReplicaStore(db *sql.DB) *ReplicaStore { return &ReplicaStore{db: db} }

// SetReplicaStore enables the record; without it no stack keeps its counts.
func (m *Manager) SetReplicaStore(s *ReplicaStore) { m.replicas = s }

// ReplicasKept reports whether the stack keeps the number of containers
// its services run instead of following the file.
func (m *Manager) ReplicasKept(name string) bool {
	if m.replicas == nil {
		return false
	}
	var n int
	if err := m.replicas.db.QueryRow(`SELECT COUNT(*) FROM stack_replicas_kept WHERE stack = ?`, name).Scan(&n); err != nil {
		slog.Warn("read replica record of stack", "stack", name, "err", err)
		return true
	}
	return n > 0
}

// MarkAdopted records a stack the compose engine took over from classic.
func (m *Manager) MarkAdopted(name string) {
	if m.replicas == nil || ValidateName(name) != nil {
		return
	}
	if _, err := m.replicas.db.Exec(`INSERT INTO stack_replicas_kept (stack) VALUES (?) ON CONFLICT (stack) DO NOTHING`, name); err != nil {
		slog.Warn("record stack adopted from classic", "stack", name, "err", err)
	}
}

// FollowFileReplicas lets the stack follow scale and deploy.replicas of
// its file from the next deploy on.
func (m *Manager) FollowFileReplicas(ctx context.Context, name string) error {
	if m.replicas == nil {
		return fmt.Errorf("replica records are not enabled")
	}
	if err := ValidateName(name); err != nil {
		return err
	}
	_, err := m.replicas.db.ExecContext(ctx, `DELETE FROM stack_replicas_kept WHERE stack = ?`, name)
	return err
}
