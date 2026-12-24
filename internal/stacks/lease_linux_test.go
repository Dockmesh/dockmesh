package stacks

import (
	"errors"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// A container can hold leases on files of its own in the stack folder. The
// check for outside changes runs for every stack at the start, so it
// reports such a file instead of waiting for it.
func TestModifiedOutsideDoesNotWaitForLease(t *testing.T) {
	m := newSumManager(t)
	if _, err := m.Create("web", linkCompose, ""); err != nil {
		t.Fatal(err)
	}
	holder, err := os.Open(filepath.Join(m.Root(), "web", "compose.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	if _, err := unix.FcntlInt(holder.Fd(), unix.F_SETLEASE, unix.F_WRLCK); err != nil {
		t.Skipf("no leases on this file system: %v", err)
	}
	start := time.Now()
	_, err = m.ModifiedOutside("web")
	if !errors.Is(err, syscall.EAGAIN) {
		t.Errorf("error %v", err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("took %s", took)
	}
}

func TestReadStackFileWaitsForLease(t *testing.T) {
	path := filepath.Join(t.TempDir(), "compose.yaml")
	if err := os.WriteFile(path, []byte("content"), 0o600); err != nil {
		t.Fatal(err)
	}
	holder, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	fd := holder.Fd()
	asked := make(chan os.Signal, 1)
	signal.Notify(asked, syscall.SIGIO)
	defer signal.Stop(asked)
	if _, err := unix.FcntlInt(fd, unix.F_SETLEASE, unix.F_WRLCK); err != nil {
		t.Skipf("no leases on this file system: %v", err)
	}
	released := make(chan struct{})
	go func() {
		defer close(released)
		<-asked
		time.Sleep(100 * time.Millisecond)
		_, _ = unix.FcntlInt(fd, unix.F_SETLEASE, unix.F_UNLCK)
	}()
	b, err := ReadStackFile(path)
	if err != nil || string(b) != "content" {
		t.Fatalf("%q, %v", b, err)
	}
	<-released
}
