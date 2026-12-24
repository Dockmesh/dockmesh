package safepath

import (
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// A file server that exports the stack folder holds leases on its files
// (NFS delegations, SMB oplocks) and gives them back when asked.
func TestWaitsForLease(t *testing.T) {
	for name, tt := range map[string]struct {
		lease int
		open  func(root *os.Root, path string) error
	}{
		"write": {unix.F_RDLCK, func(root *os.Root, _ string) error {
			_, err := WriteFile(root, "compose.yaml", []byte("new"), 0o600)
			return err
		}},
		"read": {unix.F_WRLCK, func(_ *os.Root, path string) error {
			err := WaitLease(func() error {
				f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
				if err != nil {
					return err
				}
				return f.Close()
			})
			return err
		}},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "compose.yaml")
			if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
				t.Fatal(err)
			}
			root, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			holder, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer holder.Close()
			fd := holder.Fd()
			asked := make(chan os.Signal, 1)
			signal.Notify(asked, syscall.SIGIO)
			defer signal.Stop(asked)
			if _, err := unix.FcntlInt(fd, unix.F_SETLEASE, tt.lease); err != nil {
				t.Skipf("no leases on this file system: %v", err)
			}
			released := make(chan struct{})
			go func() {
				defer close(released)
				<-asked
				time.Sleep(100 * time.Millisecond)
				_, _ = unix.FcntlInt(fd, unix.F_SETLEASE, unix.F_UNLCK)
			}()
			if err := tt.open(root, path); err != nil {
				t.Fatal(err)
			}
			<-released
		})
	}
}
