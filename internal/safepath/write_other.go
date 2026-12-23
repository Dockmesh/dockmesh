//go:build !unix

package safepath

import (
	"fmt"
	"os"
)

// openRegular opens the regular file name for writing. The file must be
// the one Lstat saw, so a link that takes its place is not written.
func openRegular(root *os.Root, name string) (*os.File, error) {
	fi, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: %w", name, errNotRegular)
	}
	f, err := openChecked(func(flag int) (*os.File, error) { return root.OpenFile(name, flag, 0) }, name)
	if err != nil {
		return nil, err
	}
	got, err := f.Stat()
	if err != nil || !os.SameFile(fi, got) {
		f.Close()
		return nil, fmt.Errorf("%s: %w", name, errNotRegular)
	}
	return f, nil
}
