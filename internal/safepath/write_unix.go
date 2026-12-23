//go:build unix

package safepath

import (
	"io/fs"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// openRegular opens the regular file name for writing. os.Root resolves a
// link in the last element even with O_NOFOLLOW, so only the directory is
// opened through it.
func openRegular(root *os.Root, name string) (*os.File, error) {
	dir, err := root.Open(filepath.Dir(name))
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	return openChecked(func(flag int) (*os.File, error) {
		for {
			fd, err := unix.Openat(int(dir.Fd()), filepath.Base(name), flag|unix.O_NOFOLLOW|unix.O_NOCTTY|unix.O_CLOEXEC, 0) //nolint:gosec // a file descriptor fits an int
			if err == unix.EINTR {
				continue
			}
			if err != nil {
				return nil, &fs.PathError{Op: "openat", Path: name, Err: err}
			}
			return os.NewFile(uintptr(fd), name), nil //nolint:gosec // a valid descriptor is not negative
		}
	}, name)
}
