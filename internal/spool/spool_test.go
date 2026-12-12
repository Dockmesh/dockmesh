package spool

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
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
		{"fits", 100, reserveBytes + 101, true},
		{"archive would use the reserve", 100, reserveBytes + 100, false},
		{"unknown size", 0, reserveBytes + 1, true},
		{"unknown size, disk almost full", 0, reserveBytes, false},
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
	free := uint64(reserveBytes) + 1
	fakeFree(t, func() uint64 { return free })
	f, err := Create(WebDAVUpload, 0)
	if err != nil {
		t.Fatal(err)
	}
	free = 10
	n, err := io.Copy(f, io.LimitReader(zeros{}, 4*checkBytes))
	if !errors.Is(err, ErrNoSpace) || n < checkBytes || n > 2*checkBytes {
		t.Fatalf("copied %d: %v", n, err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if left := entries(t, d); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

func TestInitRemovesLeftovers(t *testing.T) {
	tmp, data := t.TempDir(), t.TempDir()
	t.Setenv("TMPDIR", tmp)
	t.Cleanup(func() { dir.Store(nil) })
	d := filepath.Join(data, DirName)
	if err := os.MkdirAll(d, 0o700); err != nil {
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
	if got := strings.Join(entries(t, tmp), " "); got != "dockmesh-webdav-4 other" {
		t.Errorf("temp dir: %s", got)
	}
}
