//go:build unix

package secrets

import (
	"errors"
	"os"
	"syscall"
)

// oNoFollow refuses a symlink planted as the lock file: as root, its target
// would change owner. O_NONBLOCK keeps a FIFO from hanging the open.
const oNoFollow = syscall.O_NOFOLLOW | syscall.O_NONBLOCK

func lockFile(f *os.File) error {
	err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return ErrRotationRunning
	}
	return err
}
