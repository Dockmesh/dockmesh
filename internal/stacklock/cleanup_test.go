package stacklock

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestTryLockAfterCleanup(t *testing.T) {
	key := HostKey("local", "web")
	t.Run("waits for a cleanup", func(t *testing.T) {
		l := New()
		cleanup, err := l.TryLock(key, OpCleanup)
		if err != nil {
			t.Fatal(err)
		}
		time.AfterFunc(30*time.Millisecond, cleanup)
		release, err := l.TryLockAfterCleanup(t.Context(), key, OpDeploy)
		if err != nil {
			t.Fatalf("not waited: %v", err)
		}
		release()
	})
	t.Run("does not queue behind who comes next", func(t *testing.T) {
		l := New()
		cleanup, err := l.TryLock(key, OpCleanup)
		if err != nil {
			t.Fatal(err)
		}
		got := make(chan error, 1)
		go func() {
			release, err := l.TryLockAfterCleanup(t.Context(), key, OpDeploy)
			if err == nil {
				release()
			}
			got <- err
		}()
		time.Sleep(20 * time.Millisecond)
		// The migration takes over in the same step, before the waiter wakes.
		l.mu.Lock()
		l.held[key] = holder{op: OpMigration, since: l.now()}
		l.broadcastLocked()
		l.mu.Unlock()
		_ = cleanup
		select {
		case err := <-got:
			var busy *BusyError
			if !errors.As(err, &busy) || busy.Operation != OpMigration {
				t.Errorf("err = %v, want busy with a migration", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("still waiting behind the migration")
		}
	})
	t.Run("ends with the request", func(t *testing.T) {
		l := New()
		cleanup, err := l.TryLock(key, OpCleanup)
		if err != nil {
			t.Fatal(err)
		}
		defer cleanup()
		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(20*time.Millisecond, cancel)
		var busy *BusyError
		if _, err := l.TryLockAfterCleanup(ctx, key, OpDeploy); !errors.As(err, &busy) {
			t.Errorf("err = %v, want busy", err)
		}
	})
	t.Run("refuses any other operation at once", func(t *testing.T) {
		l := New()
		deploy, err := l.TryLock(key, OpDeploy)
		if err != nil {
			t.Fatal(err)
		}
		defer deploy()
		start := time.Now()
		var busy *BusyError
		if _, err := l.TryLockAfterCleanup(t.Context(), key, OpStop); !errors.As(err, &busy) || busy.Operation != OpDeploy {
			t.Errorf("err = %v, want busy with a deploy", err)
		}
		if d := time.Since(start); d > 5*time.Second {
			t.Errorf("waited %s", d)
		}
	})
}
