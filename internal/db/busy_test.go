package db

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestOpenDoesNotSyncInsideCommits(t *testing.T) {
	d, err := Open(filepath.Join(t.TempDir(), "sync.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	var mode int
	if err := d.QueryRow(`PRAGMA synchronous`).Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if mode != 1 {
		t.Fatalf("synchronous = %d, want 1 (NORMAL)", mode)
	}
}

func TestRetryBusyOutlastsAnotherWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "busy.db")
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.Exec(`CREATE TABLE t (n INTEGER)`); err != nil {
		t.Fatal(err)
	}
	// Waits one busy_timeout, then retries.
	ctx := context.Background()
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(5500*time.Millisecond, func() { _ = tx.Rollback() })
	write := func() error { _, err := d.Exec(`INSERT INTO t (n) VALUES (1)`); return err }
	if err := write(); !IsBusy(err) {
		t.Fatalf("write during another transaction = %v, want busy", err)
	}
	if err := RetryBusy(ctx, time.Minute, write); err != nil {
		t.Fatalf("retried write = %v", err)
	}
	var n int
	if err := d.QueryRow(`SELECT COUNT(*) FROM t`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("rows = %d, %v, want 1", n, err)
	}
}

func TestDeleteBatched(t *testing.T) {
	d, err := Open(filepath.Join(t.TempDir(), "del.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.Exec(`CREATE TABLE t (id INTEGER PRIMARY KEY, keep INTEGER)`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`WITH RECURSIVE m(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM m WHERE i < 12000)
		INSERT INTO t SELECT i, i % 100 = 0 FROM m`); err != nil {
		t.Fatal(err)
	}
	n, err := DeleteBatched(context.Background(), d, "t", "keep = ? ORDER BY id", 0)
	if err != nil || n != 11880 {
		t.Fatalf("deleted %d, %v, want 11880", n, err)
	}
	var left int
	if err := d.QueryRow(`SELECT COUNT(*) FROM t`).Scan(&left); err != nil || left != 120 {
		t.Fatalf("left %d, %v, want 120", left, err)
	}
}
