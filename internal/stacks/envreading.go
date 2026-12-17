package stacks

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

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
func (m *Manager) EnvReading(ctx context.Context, name string) envfile.Reading {
	if m.envReadings == nil || m.envUnchecked.Load() {
		return envfile.Legacy
	}
	legacy, err := m.envReadings.legacy(ctx, name)
	if err != nil {
		slog.Warn("read .env reading of stack", "stack", name, "err", err)
		return envfile.Legacy
	}
	if legacy {
		return envfile.Legacy
	}
	return envfile.Compose
}

// ErrEnvReadingsUnchecked refuses a switch while the start-up marking failed.
var ErrEnvReadingsUnchecked = errors.New("the .env readings could not be checked at start")

// EnvReadingsUnchecked is set while the last start-up marking failed.
func (m *Manager) EnvReadingsUnchecked() bool { return m.envUnchecked.Load() }

// SetEnvReading changes how the stack's .env is read from the next deploy on.
func (m *Manager) SetEnvReading(ctx context.Context, name string, r envfile.Reading) error {
	if m.envReadings == nil {
		return fmt.Errorf("stack .env readings are not enabled")
	}
	if m.envUnchecked.Load() {
		return ErrEnvReadingsUnchecked
	}
	if err := ValidateName(name); err != nil {
		return err
	}
	return m.envReadings.set(ctx, name, r)
}

// MarkLegacyEnvs marks, once, every stack whose .env reads differently
// under compose's rules, or can't be read at all, as legacy. The scan row and the
// marks are written in one transaction, so a later start never scans
// again and a stack created after the first successful start is never
// marked.
//
// When it fails, every stack reads the legacy way until a later start
// succeeds: an unmarked stack would otherwise get compose's values. A
// stack created in between was deployed the legacy way, so that start
// marks it like the older ones.
func (m *Manager) MarkLegacyEnvs(ctx context.Context) error {
	if m.envReadings == nil {
		return nil
	}
	err := m.markLegacyEnvs(ctx)
	m.envUnchecked.Store(err != nil)
	return err
}

func (m *Manager) markLegacyEnvs(ctx context.Context) error {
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
	// Every directory counts, also one without compose.yaml that is
	// recovered later.
	entries, err := os.ReadDir(m.rootAbs)
	if err != nil {
		return err
	}
	var marked []string
	for _, e := range entries {
		if !e.IsDir() || ValidateName(e.Name()) != nil {
			continue
		}
		env, err := m.readEnv(filepath.Join(m.rootAbs, e.Name()))
		if err == nil {
			if keys, unreadable := envfile.Diff(env); len(keys) == 0 && !unreadable {
				continue
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO stack_env_legacy (stack) VALUES (?) ON CONFLICT (stack) DO NOTHING`, e.Name()); err != nil {
			return err
		}
		marked = append(marked, e.Name())
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if len(marked) > 0 {
		slog.Info("stacks keep the legacy .env reading", "stacks", marked)
	}
	return nil
}
