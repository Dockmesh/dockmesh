package linkguard

import (
	"fmt"
	"os"
	"strings"
	"syscall"
)

// descriptorPath asks the kernel for the path of f. ok is false without
// /proc.
func descriptorPath(f *os.File) (path string, ok bool, err error) {
	fi, err := f.Stat()
	if err != nil {
		return "", false, err
	}
	if st, isUnix := fi.Sys().(*syscall.Stat_t); isUnix && st.Nlink == 0 {
		return "", false, ErrMoved
	}
	conn, err := f.SyscallConn()
	if err != nil {
		return "", false, err
	}
	var lerr error
	if err := conn.Control(func(fd uintptr) {
		path, lerr = os.Readlink(fmt.Sprintf("/proc/self/fd/%d", fd))
	}); err != nil {
		return "", false, err
	}
	if lerr != nil {
		return "", false, nil //nolint:nilerr // no /proc, the caller compares by name
	}
	// One name of a file with several was removed.
	if strings.HasSuffix(path, " (deleted)") {
		return "", false, ErrMoved
	}
	return path, true, nil
}
