package db

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"os"
)

// Sync makes every commit so far survive a power cut. Commits themselves
// don't wait for the disk (see Open); call it before acknowledging a change
// that must not come undone. It doesn't take the write lock. SQLite locks
// other files than the log, so closing it here releases none of its locks.
func Sync(ctx context.Context, d *sql.DB) error {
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
