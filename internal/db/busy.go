package db

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// yieldPause lets writers waiting for the write lock in between two
// batches: SQLite's busy handler sleeps up to 100 ms between tries.
const yieldPause = 110 * time.Millisecond

const (
	deleteBatch    = 5000
	deleteBusyWait = 30 * time.Second
)

// IsBusy reports whether err means another connection held the write lock
// for longer than busy_timeout. The statement had no effect.
func IsBusy(err error) bool {
	var se *sqlite.Error
	return errors.As(err, &se) && se.Code()&0xff == sqlite3.SQLITE_BUSY
}

// RetryBusy runs write until it doesn't fail as busy, for at most limit on
// top of the last attempt's busy_timeout.
func RetryBusy(ctx context.Context, limit time.Duration, write func() error) error {
	end := time.Now().Add(limit)
	for {
		err := write()
		if !IsBusy(err) || time.Now().After(end) {
			return err
		}
		if serr := Yield(ctx); serr != nil {
			return err
		}
	}
}

// Yield pauses between the batches of a long write.
func Yield(ctx context.Context) error {
	t := time.NewTimer(yieldPause)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// DeleteBatched deletes the rows of table matching where, a batch per
// transaction. where may end in an ORDER BY. Both must be constants.
func DeleteBatched(ctx context.Context, d *sql.DB, table, where string, args ...any) error {
	q := `DELETE FROM ` + table + ` WHERE rowid IN (SELECT rowid FROM ` + table + ` WHERE ` + where + ` LIMIT ?)` //nolint:gosec // constants, see above
	args = append(args[:len(args):len(args)], deleteBatch)
	for {
		var n int64
		if err := RetryBusy(ctx, deleteBusyWait, func() error {
			res, err := d.ExecContext(ctx, q, args...)
			if err != nil {
				return err
			}
			n, err = res.RowsAffected()
			return err
		}); err != nil {
			return err
		}
		if n < deleteBatch {
			return nil
		}
		if err := Yield(ctx); err != nil {
			return err
		}
	}
}
