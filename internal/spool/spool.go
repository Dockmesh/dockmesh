// Package spool holds temporary copies of backup archives and volumes.
// They can be as large as the backups themselves, so they go to the data
// directory instead of the system's temp directory, which is often a small
// file system or memory.
package spool

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/dockmesh/dockmesh/internal/diskfree"
	"github.com/dockmesh/dockmesh/internal/operations"
)

// DirName is the spool directory below the data directory.
const DirName = "backup-spool"

// Name patterns of the spooled files.
const (
	RestoreArchive = "dm-restore-archive-*"
	WebDAVUpload   = "dockmesh-webdav-*"
	VolumeArchive  = "dm-volbak-*"
)

const (
	// reserveBytes stays free next to the spooled files: the database
	// lives on the same disk.
	reserveBytes int64 = 256 << 20
	// checkBytes is how much is written between free-space checks.
	checkBytes int64 = 16 << 20
	// tempLeftoverAge is when a file in the system's temp directory, where
	// older versions spooled, counts as left behind.
	tempLeftoverAge = 24 * time.Hour
)

// ErrNoSpace means the spool directory has too little free space.
var ErrNoSpace = errors.New("not enough free disk space on the Dockmesh server")

var (
	dir       atomic.Pointer[string]
	freeBytes = diskfree.Bytes
)

// Init makes dataDir's spool directory the place for new files. It empties
// the directory and removes old files of earlier versions from the
// system's temp directory, as a crash leaves them behind. Until it is
// called, files go to the system's temp directory.
func Init(dataDir string) error {
	removeTempLeftovers(os.TempDir(), time.Now().Add(-tempLeftoverAge))
	d := filepath.Join(dataDir, DirName)
	if err := os.RemoveAll(d); err != nil {
		return err
	}
	if err := os.MkdirAll(d, 0o700); err != nil {
		return err
	}
	dir.Store(&d)
	return nil
}

func removeTempLeftovers(tmp string, before time.Time) {
	for _, pattern := range []string{RestoreArchive, WebDAVUpload, VolumeArchive} {
		names, _ := filepath.Glob(filepath.Join(tmp, pattern))
		for _, n := range names {
			if fi, err := os.Lstat(n); err == nil && fi.Mode().IsRegular() && fi.ModTime().Before(before) {
				_ = os.Remove(n)
			}
		}
	}
}

// File is a spooled file. Writing to it fails with ErrNoSpace before the
// disk is full; Close removes it.
type File struct {
	*os.File
	sinceCheck int64
}

// Create creates a spooled file that will hold size bytes, 0 when unknown.
func Create(pattern string, size int64) (*File, error) {
	d := os.TempDir()
	if p := dir.Load(); p != nil {
		d = *p
	}
	if err := checkFree(d, size); err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(d, pattern)
	if err != nil {
		return nil, fmt.Errorf("temporary file: %w", err)
	}
	return &File{File: f}, nil
}

func checkFree(d string, size int64) error {
	avail, ok := freeBytes(d)
	if !ok || avail > uint64(max(size, 0))+uint64(reserveBytes) {
		return nil
	}
	if size > 0 {
		return fmt.Errorf("%w: its data directory needs %s for a temporary copy of the archive and %s to spare, %s are free",
			ErrNoSpace, operations.HumanBytes(size), operations.HumanBytes(reserveBytes), operations.HumanBytes(int64(avail))) //nolint:gosec // below size+reserve
	}
	return fmt.Errorf("%w: a temporary copy would leave less than %s in its data directory", ErrNoSpace, operations.HumanBytes(reserveBytes))
}

func (f *File) Write(p []byte) (int, error) {
	if f.sinceCheck >= checkBytes {
		if err := checkFree(filepath.Dir(f.Name()), 0); err != nil {
			return 0, err
		}
		f.sinceCheck = 0
	}
	n, err := f.File.Write(p)
	f.sinceCheck += int64(n)
	return n, err
}

// ReadFrom keeps io.Copy from bypassing Write through os.File.
func (f *File) ReadFrom(r io.Reader) (int64, error) {
	return io.Copy(struct{ io.Writer }{f}, r)
}

// Close closes and removes the file.
func (f *File) Close() error {
	err := f.File.Close()
	if rerr := os.Remove(f.Name()); err == nil && !errors.Is(rerr, fs.ErrNotExist) {
		err = rerr
	}
	return err
}
