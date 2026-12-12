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
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"sync"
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
	DatabaseCopy   = "dockmesh-backup-*.db"
)

const (
	// reserveBytes stays free next to the spooled files: the database
	// lives on the same disk.
	reserveBytes int64 = 250_000_000
	// stepBytes is how much space a file of unknown size claims at a time.
	stepBytes int64 = 16 << 20
	// tempLeftoverAge is when a file in the system's temp directory, where
	// older versions spooled, counts as left behind.
	tempLeftoverAge = 24 * time.Hour
)

// ErrNoSpace means a temporary copy doesn't fit on the disk.
var ErrNoSpace = errors.New("not enough free disk space on the Dockmesh server")

var (
	dir       atomic.Pointer[string]
	freeBytes = diskfree.Bytes

	mu sync.Mutex
	// claimed is the space open files may still fill, so files written at
	// the same time don't count on the same free space.
	claimed int64
)

// Init makes dataDir's spool directory the place for new files. It empties
// the directory and removes old files of earlier versions from the
// system's temp directory, as a crash leaves them behind. Until it is
// called, files go to the system's temp directory.
func Init(dataDir string) error {
	removeTempLeftovers(os.TempDir(), time.Now().Add(-tempLeftoverAge))
	d := filepath.Join(dataDir, DirName)
	if err := os.Mkdir(d, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	// The directory itself stays: it may be a mount point.
	fi, err := os.Lstat(d)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory", d)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		// Some mounts refuse this; the files in it are private either way.
		if err := os.Chmod(d, 0o700); err != nil { // #nosec G302 -- a directory
			slog.Warn("backup spool directory is open to other users", "path", d, "err", err)
		}
	}
	entries, err := os.ReadDir(d)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(d, e.Name())); err != nil {
			return err
		}
	}
	dir.Store(&d)
	return nil
}

func removeTempLeftovers(tmp string, before time.Time) {
	for _, pattern := range []string{RestoreArchive, WebDAVUpload, VolumeArchive, DatabaseCopy} {
		names, _ := filepath.Glob(filepath.Join(tmp, pattern))
		for _, n := range names {
			if fi, err := os.Lstat(n); err == nil && fi.Mode().IsRegular() && fi.ModTime().Before(before) {
				_ = os.Remove(n)
			}
		}
	}
}

// Dir is the directory for temporary copies.
func Dir() string {
	if d := dir.Load(); d != nil {
		return *d
	}
	return os.TempDir()
}

// File is a spooled file. Writing to it fails with ErrNoSpace before the
// disk is full; Close removes it. It is not safe for concurrent use.
type File struct {
	*os.File
	left int64 // claimed, not written yet
}

// Create creates a spooled file that will hold size bytes, 0 when unknown.
func Create(pattern string, size int64) (*File, error) {
	d := Dir()
	f := &File{}
	if size <= 0 {
		size = stepBytes
	}
	if err := f.claim(d, size); err != nil {
		return nil, err
	}
	osf, err := os.CreateTemp(d, pattern)
	if err != nil {
		f.release(size)
		return nil, fmt.Errorf("temporary file: %w", err)
	}
	f.File = osf
	return f, nil
}

func (f *File) claim(d string, n int64) error {
	mu.Lock()
	defer mu.Unlock()
	if avail, ok := freeBytes(d); ok && avail < uint64(claimed)+uint64(n)+uint64(reserveBytes) { //nolint:gosec // sums of sizes, never negative
		return fmt.Errorf("%w: a temporary copy needs %s and %s must stay free, but only %s are free",
			ErrNoSpace, operations.HumanBytes(n), operations.HumanBytes(reserveBytes), operations.HumanBytes(int64(avail))) //nolint:gosec // disk size
	}
	claimed += n
	f.left += n
	return nil
}

func (f *File) release(n int64) {
	mu.Lock()
	defer mu.Unlock()
	n = min(n, f.left)
	claimed -= n
	f.left -= n
}

func (f *File) Write(p []byte) (int, error) {
	if need := int64(len(p)) - f.left; need > 0 {
		if err := f.claim(filepath.Dir(f.Name()), max(need, stepBytes)); err != nil {
			return 0, err
		}
	}
	n, err := f.File.Write(p)
	f.release(int64(n))
	return n, err
}

// Filled gives back the claimed space once something else has written the
// file through its name.
func (f *File) Filled() { f.release(math.MaxInt64) }

// ReadFrom keeps io.Copy from bypassing Write through os.File.
func (f *File) ReadFrom(r io.Reader) (int64, error) {
	return io.Copy(struct{ io.Writer }{f}, r)
}

// Close closes and removes the file.
func (f *File) Close() error {
	f.release(math.MaxInt64)
	err := f.File.Close()
	if rerr := os.Remove(f.Name()); err == nil && !errors.Is(rerr, fs.ErrNotExist) {
		err = rerr
	}
	return err
}
