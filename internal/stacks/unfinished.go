package stacks

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"sync"
	"time"
)

// Operations that replace a stack's containers.
const (
	OpDeploy        = "deploy"
	OpScale         = "scale"
	OpRollingUpdate = "rolling update"
	OpImageUpdate   = "image update"
)

// Unfinished is an operation on a stack's containers that has not
// succeeded: it failed halfway (Error), still runs (Running), or ran in a
// server process that ended before it did.
type Unfinished struct {
	ID        int64      `json:"id"`
	HostID    string     `json:"host_id"`
	Stack     string     `json:"stack"`
	Op        string     `json:"op"`
	StartedAt time.Time  `json:"started_at"`
	EndedAt   *time.Time `json:"ended_at,omitempty"`
	Error     string     `json:"error,omitempty"`
	Running   bool       `json:"running"`
}

// UnfinishedStore records those operations: a row from the start, removed
// when the operation succeeds.
type UnfinishedStore struct {
	db  *sql.DB
	now func() time.Time

	mu sync.Mutex
	// running are the rows of operations this process still runs.
	running map[int64]bool
}

func NewUnfinishedStore(db *sql.DB) *UnfinishedStore {
	return &UnfinishedStore{db: db, now: time.Now, running: map[int64]bool{}}
}

// maxUnfinishedError caps the error text kept with a row.
const maxUnfinishedError = 2048

// Begin records that op starts on stack on hostID. The returned func ends
// it: a success removes the row (a deploy also the earlier rows of the
// stack on that host); an error is kept on the row, or on the earlier row
// of the same failing op, which keeps the earlier start. A failed write is
// logged and doesn't stop the operation.
func (s *UnfinishedStore) Begin(ctx context.Context, hostID, stack, op string) func(error) {
	ctx = context.WithoutCancel(ctx)
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO stack_unfinished (host_id, stack, op, started_at) VALUES (?, ?, ?, ?)`,
		hostID, stack, op, s.now().UTC().Format(time.RFC3339Nano))
	var id int64
	if err == nil {
		id, err = res.LastInsertId()
	}
	if err != nil {
		slog.Warn("record the start of a stack operation", "stack", stack, "host", hostID, "op", op, "err", err)
		return func(error) {}
	}
	s.mu.Lock()
	s.running[id] = true
	s.mu.Unlock()
	var once sync.Once
	return func(opErr error) {
		once.Do(func() { s.end(ctx, id, hostID, stack, op, opErr) })
	}
}

func (s *UnfinishedStore) end(ctx context.Context, id int64, hostID, stack, op string, opErr error) {
	defer func() {
		s.mu.Lock()
		delete(s.running, id)
		s.mu.Unlock()
	}()
	var err error
	switch {
	case opErr != nil:
		msg := opErr.Error()
		if len(msg) > maxUnfinishedError {
			msg = msg[:maxUnfinishedError] + "…"
		}
		var earlier int64
		qerr := s.db.QueryRowContext(ctx, `SELECT id FROM stack_unfinished WHERE host_id = ? AND stack = ? AND op = ? AND error != '' AND id < ? ORDER BY id LIMIT 1`,
			hostID, stack, op, id).Scan(&earlier)
		switch {
		case qerr == nil:
			if _, err = s.db.ExecContext(ctx, `DELETE FROM stack_unfinished WHERE id = ?`, id); err == nil {
				_, err = s.db.ExecContext(ctx, `UPDATE stack_unfinished SET ended_at = ?, error = ? WHERE id = ?`,
					s.now().UTC().Format(time.RFC3339Nano), msg, earlier)
			}
		case errors.Is(qerr, sql.ErrNoRows):
			_, err = s.db.ExecContext(ctx, `UPDATE stack_unfinished SET ended_at = ?, error = ? WHERE id = ?`,
				s.now().UTC().Format(time.RFC3339Nano), msg, id)
		default:
			err = qerr
		}
	case op == OpDeploy:
		_, err = s.db.ExecContext(ctx, `DELETE FROM stack_unfinished WHERE host_id = ? AND stack = ? AND id <= ?`, hostID, stack, id)
	default:
		_, err = s.db.ExecContext(ctx, `DELETE FROM stack_unfinished WHERE id = ?`, id)
	}
	if err != nil {
		slog.Warn("record the end of a stack operation", "stack", stack, "host", hostID, "op", op, "err", err)
	}
}

// Clear forgets the operations on stack on hostID, once its containers are
// gone.
func (s *UnfinishedStore) Clear(ctx context.Context, hostID, stack string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM stack_unfinished WHERE host_id = ? AND stack = ?`, hostID, stack)
	return err
}

// ClearStack forgets the operations on stack on every host, once the stack
// is deleted.
func (s *UnfinishedStore) ClearStack(ctx context.Context, stack string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM stack_unfinished WHERE stack = ?`, stack)
	return err
}

// Get returns the earliest operation on stack on hostID that has not
// succeeded, nil when there is none. The earliest is the one whose
// replacement may be half done; later ones failed on top of it.
func (s *UnfinishedStore) Get(ctx context.Context, hostID, stack string) (*Unfinished, error) {
	var u Unfinished
	var started string
	var ended sql.NullString
	err := s.db.QueryRowContext(ctx, `
		SELECT id, host_id, stack, op, started_at, ended_at, error FROM stack_unfinished
		WHERE host_id = ? AND stack = ? ORDER BY id LIMIT 1`, hostID, stack).
		Scan(&u.ID, &u.HostID, &u.Stack, &u.Op, &started, &ended, &u.Error)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if u.StartedAt, err = time.Parse(time.RFC3339Nano, started); err != nil {
		return nil, err
	}
	if ended.Valid {
		t, err := time.Parse(time.RFC3339Nano, ended.String)
		if err != nil {
			return nil, err
		}
		u.EndedAt = &t
	}
	s.mu.Lock()
	u.Running = s.running[u.ID]
	s.mu.Unlock()
	return &u, nil
}
