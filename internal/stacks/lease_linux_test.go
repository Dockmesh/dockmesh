package stacks

import (
	"errors"
	"os"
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
