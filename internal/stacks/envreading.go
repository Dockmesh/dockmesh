package stacks

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"

	"github.com/dockmesh/dockmesh/internal/envfile"
)

// envScanRow asks for the one-time scan that marks the stacks of an
// upgraded install whose .env reads differently under compose's rules.
const envScanRow = "@scan"

// EnvReadingStore records the stacks that keep the legacy .env reading.
// Every other stack is read with docker compose's rules.
type EnvReadingStore struct{ db *sql.DB }

func NewEnvReadingStore(db *sql.DB) *EnvReadingStore { return &EnvReadingStore{db: db} }

func (s *EnvReadingStore) legacy(ctx context.Context, stack string) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM stack_env_legacy WHERE stack = ?`, stack).Scan(&n)
	return n > 0, err
}

func (s *EnvReadingStore) set(ctx context.Context, stack string, r envfile.Reading) error {
	var err error
	if r == envfile.Legacy {
		_, err = s.db.ExecContext(ctx, `INSERT INTO stack_env_legacy (stack) VALUES (?) ON CONFLICT (stack) DO NOTHING`, stack)
	} else {
		_, err = s.db.ExecContext(ctx, `DELETE FROM stack_env_legacy WHERE stack = ?`, stack)
	}
	return err
}

// SetEnvReadingStore enables per-stack .env readings; without it every
// stack is read the legacy way.
func (m *Manager) SetEnvReadingStore(s *EnvReadingStore) { m.envReadings = s }

// EnvReading is how the stack's .env is read for ${VAR}.
func (m *Manager) EnvReading(name string) envfile.Reading {
	if m.envReadings == nil {
		return envfile.Legacy
	}
	legacy, err := m.envReadings.legacy(context.Background(), name)
	if err != nil {
		slog.Warn("read .env reading of stack", "stack", name, "err", err)
		return envfile.Legacy
	}
	if legacy {
		return envfile.Legacy
	}
	return envfile.Compose
}

// SetEnvReading changes how the stack's .env is read from the next deploy on.
func (m *Manager) SetEnvReading(ctx context.Context, name string, r envfile.Reading) error {
	if m.envReadings == nil {
		return fmt.Errorf("stack .env readings are not enabled")
	}
	if err := ValidateName(name); err != nil {
		return err
	}
	return m.envReadings.set(ctx, name, r)
}

// MarkLegacyEnvs runs once after the upgrade that introduced compose's
// reading: every stack whose .env reads differently keeps the legacy
// reading. A .env that can't be read is marked too. The scan row and the
// marks are written in one transaction, so a later start never scans
// again and a stack created after the upgrade is never marked.
func (m *Manager) MarkLegacyEnvs(ctx context.Context) error {
	if m.envReadings == nil {
		return nil
	}
	tx, err := m.envReadings.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `DELETE FROM stack_env_legacy WHERE stack = ?`, envScanRow)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	var marked []string
	for _, s := range m.List() {
		d, err := m.Get(s.Name)
		if err == ErrNotFound {
			continue
		}
		if err == nil {
			if keys, unreadable := envfile.Diff(d.Env); len(keys) == 0 && !unreadable {
				continue
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO stack_env_legacy (stack) VALUES (?) ON CONFLICT (stack) DO NOTHING`, s.Name); err != nil {
			return err
		}
		marked = append(marked, s.Name)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if len(marked) > 0 {
		slog.Info("stacks keep the legacy .env reading", "stacks", marked)
	}
	return nil
}
