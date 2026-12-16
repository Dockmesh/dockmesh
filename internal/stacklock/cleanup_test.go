package stacklock

import (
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
		release, err := l.TryLockAfterCleanup(key, OpDeploy)
		if err != nil {
			t.Fatalf("not waited: %v", err)
		}
		release()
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
		if _, err := l.TryLockAfterCleanup(key, OpStop); !errors.As(err, &busy) || busy.Operation != OpDeploy {
			t.Errorf("err = %v, want busy with a deploy", err)
		}
		if d := time.Since(start); d > 5*time.Second {
			t.Errorf("waited %s", d)
		}
	})
}
