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

func (s *ReplicaStore) kept(stack string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM stack_replicas_kept WHERE stack = ?`, stack).Scan(&n)
	return n > 0, err
}

func (s *ReplicaStore) add(stack string) error {
	_, err := s.db.Exec(`INSERT INTO stack_replicas_kept (stack) VALUES (?) ON CONFLICT (stack) DO NOTHING`, stack)
	return err
}

func (s *ReplicaStore) deleteStack(ctx context.Context, stack string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM stack_replicas_kept WHERE stack = ?`, stack)
	return err
}

// SetReplicaStore enables the record; without it no stack keeps its counts.
func (m *Manager) SetReplicaStore(s *ReplicaStore) { m.replicas = s }

// ReplicasKept reports whether the stack keeps the number of containers
// its services run instead of following the file.
func (m *Manager) ReplicasKept(name string) bool {
	if m.replicas == nil {
		return false
	}
	kept, err := m.replicas.kept(name)
	if err != nil {
		slog.Warn("read replica record of stack", "stack", name, "err", err)
		return true
	}
	return kept
}

// MarkAdopted records a stack the compose engine took over from classic.
func (m *Manager) MarkAdopted(name string) {
	if m.replicas == nil || ValidateName(name) != nil {
		return
	}
	if err := m.replicas.add(name); err != nil {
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
	return m.replicas.deleteStack(ctx, name)
}
