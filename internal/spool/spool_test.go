package spool

import (
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func fakeFree(t *testing.T, free func() uint64) {
	t.Helper()
	old := freeBytes
	freeBytes = func(string) (uint64, bool) { return free(), true }
	t.Cleanup(func() { freeBytes = old })
}

func initSpool(t *testing.T) string {
	t.Helper()
	t.Setenv("TMPDIR", t.TempDir())
	data := t.TempDir()
	if err := Init(data); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dir.Store(nil) })
	return filepath.Join(data, DirName)
}

func entries(t *testing.T, d string) []string {
	t.Helper()
	list, err := os.ReadDir(d)
	if err != nil {
		t.Fatal(err)
	}
	out := []string{}
	for _, e := range list {
		out = append(out, e.Name())
	}
	return out
}

func TestCreateChecksFreeSpace(t *testing.T) {
	d := initSpool(t)
	tests := []struct {
		name       string
		size, free int64
		ok         bool
	}{
		{"fits", 100, reserveBytes + 100, true},
		{"archive would use the reserve", 100, reserveBytes + 99, false},
		{"unknown size", 0, reserveBytes + stepBytes, true},
		{"unknown size, disk almost full", 0, reserveBytes + stepBytes - 1, false},
		{"absurd size", math.MaxInt64, reserveBytes, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeFree(t, func() uint64 { return uint64(tt.free) })
			f, err := Create(RestoreArchive, tt.size)
			if tt.ok {
				if err != nil {
					t.Fatal(err)
				}
				if filepath.Dir(f.Name()) != d {
					t.Errorf("spooled to %s", f.Name())
				}
				if err := f.Close(); err != nil {
					t.Fatal(err)
				}
			} else if !errors.Is(err, ErrNoSpace) {
				t.Fatalf("err = %v", err)
			}
			if left := entries(t, d); len(left) != 0 {
				t.Errorf("left behind: %v", left)
			}
		})
	}
}

// The disk fills up while the file is written, also through io.Copy.
func TestWriteStopsBeforeDiskIsFull(t *testing.T) {
	d := initSpool(t)
	free := uint64(reserveBytes + stepBytes)
	fakeFree(t, func() uint64 { return free })
	f, err := Create(WebDAVUpload, 0)
	if err != nil {
		t.Fatal(err)
	}
	free = 10
	n, err := io.Copy(f, io.LimitReader(zeros{}, 4*stepBytes))
	if !errors.Is(err, ErrNoSpace) || n != stepBytes {
		t.Fatalf("copied %d: %v", n, err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if left := entries(t, d); len(left) != 0 || claimed != 0 {
		t.Errorf("left behind: %v, %d claimed", left, claimed)
	}
}

// Files open at the same time never count on the same free space.
func TestParallelFilesShareFreeSpace(t *testing.T) {
	initSpool(t)
	fakeFree(t, func() uint64 { return uint64(reserveBytes + 250) })
	var wg sync.WaitGroup
	var ok atomic.Int32
	files := make(chan *File, 40)
	for range 40 {
		wg.Go(func() {
			f, err := Create(RestoreArchive, 100)
			if err == nil {
				ok.Add(1)
				files <- f
			} else if !errors.Is(err, ErrNoSpace) {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	close(files)
	if ok.Load() != 2 {
		t.Errorf("%d files of 100 bytes accepted with room for 250", ok.Load())
	}
	for f := range files {
		if err := f.Close(); err != nil {
			t.Error(err)
		}
	}
	if claimed != 0 {
		t.Errorf("%d bytes still claimed", claimed)
	}
}

func TestFilledReleasesTheClaim(t *testing.T) {
	initSpool(t)
	fakeFree(t, func() uint64 { return uint64(reserveBytes + 150) })
	a, err := Create(DatabaseCopy, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if _, err := Create(RestoreArchive, 100); !errors.Is(err, ErrNoSpace) {
		t.Fatalf("claimed space given out twice: %v", err)
	}
	a.Filled()
	b, err := Create(RestoreArchive, 100)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
}

// A link in place of the directory is not followed: nothing is deleted
// where it points.
func TestInitRefusesLink(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	data, other := t.TempDir(), t.TempDir()
	keep := filepath.Join(other, "keep")
	if err := os.WriteFile(keep, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, filepath.Join(data, DirName)); err != nil {
		t.Skip(err)
	}
	if err := Init(data); err == nil {
		t.Error("accepted a link")
	}
	if _, err := os.Stat(keep); err != nil {
		t.Error(err)
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

func TestInitRemovesLeftovers(t *testing.T) {
	tmp, data := t.TempDir(), t.TempDir()
	t.Setenv("TMPDIR", tmp)
	t.Cleanup(func() { dir.Store(nil) })
	d := filepath.Join(data, DirName)
	if err := os.Mkdir(d, 0o755); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * tempLeftoverAge)
	for p, mtime := range map[string]time.Time{
		filepath.Join(d, "dm-restore-archive-1"):   time.Now(),
		filepath.Join(tmp, "dm-restore-archive-2"): old,
		filepath.Join(tmp, "dockmesh-webdav-3"):    old,
		filepath.Join(tmp, "dockmesh-webdav-4"):    time.Now(),
		filepath.Join(tmp, "other"):                old,
	} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}
	if err := Init(data); err != nil {
		t.Fatal(err)
	}
	if got := entries(t, d); len(got) != 0 {
		t.Errorf("spool: %v", got)
	}
	if fi, err := os.Stat(d); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("spool mode: %v %v", fi.Mode(), err)
	}
	if got := strings.Join(entries(t, tmp), " "); got != "dockmesh-webdav-4 other" {
		t.Errorf("temp dir: %s", got)
	}
}
