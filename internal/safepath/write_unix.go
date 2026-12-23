//go:build unix

package safepath

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// openRegular opens the regular file name for writing. os.Root resolves a
// link in the last element even with O_NOFOLLOW, so only the directory is
// opened through it. O_NONBLOCK keeps a FIFO in place of the directory
// from blocking.
func openRegular(root *os.Root, name string) (*os.File, error) {
	dir, err := root.OpenFile(filepath.Dir(name), os.O_RDONLY|unix.O_DIRECTORY|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	// Opening a device can already have an effect, so it isn't opened just
	// to find out what it is.
	var st unix.Stat_t
	if err := unix.Fstatat(int(dir.Fd()), filepath.Base(name), &st, unix.AT_SYMLINK_NOFOLLOW); err != nil { //nolint:gosec // a file descriptor fits an int
		return nil, &fs.PathError{Op: "fstatat", Path: name, Err: err}
	}
	if t := uint32(st.Mode) & unix.S_IFMT; t == unix.S_IFCHR || t == unix.S_IFBLK { //nolint:unconvert // 16 bits on darwin
		return nil, fmt.Errorf("%s: %w", name, errNotRegular)
	}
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
