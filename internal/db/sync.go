package db

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"sync"
	"sync/atomic"
)

// syncState lets callers that arrive during a sync share the next one.
type syncState struct {
	asked atomic.Int64
	mu    sync.Mutex
	done  int64
}

var syncStates sync.Map // *sql.DB → *syncState

// Sync makes every commit so far survive a power cut. Commits themselves
// don't wait for the disk (see Open); call it before acknowledging a change
// that must not come undone. It doesn't take the write lock. SQLite locks
// other files than the log, so closing it here releases none of its locks.
func Sync(ctx context.Context, d *sql.DB) error {
	v, _ := syncStates.LoadOrStore(d, &syncState{})
	st := v.(*syncState)
	ticket := st.asked.Add(1)
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.done >= ticket {
		return nil
	}
	covers := st.asked.Load()
	if err := syncLog(ctx, d); err != nil {
		return err
	}
	st.done = covers
	return nil
}

func syncLog(ctx context.Context, d *sql.DB) error {
	var path string
	if err := d.QueryRowContext(ctx, `SELECT file FROM pragma_database_list WHERE name = 'main'`).Scan(&path); err != nil {
		return err
	}
	// Read-write, because Windows refuses to flush a read-only handle.
	f, err := os.OpenFile(path+"-wal", os.O_RDWR, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
