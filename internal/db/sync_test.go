package db

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
)

func TestSyncConcurrentKeepsLocks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.db")
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	ctx := context.Background()
	if err := Sync(ctx, d); err != nil {
		t.Fatalf("sync without a log: %v", err)
	}
	if _, err := d.Exec(`CREATE TABLE t (n INTEGER)`); err != nil {
		t.Fatal(err)
	}
	tx, err := d.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	var wg sync.WaitGroup
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := Sync(ctx, d); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	// Closing the log file must not drop the lock of the open transaction.
	other, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, err := other.Exec(`INSERT INTO t (n) VALUES (1)`); !IsBusy(err) {
		t.Fatalf("second writer = %v, want busy", err)
	}
}
