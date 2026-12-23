//go:build unix

package safepath

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestWriteFile(t *testing.T) {
	const content = "new content"
	tests := []struct {
		name string
		// plant prepares the entry "f" in dir; outside is a file next to it.
		plant   func(t *testing.T, dir, outside string)
		want    *Replaced
		mode    fs.FileMode
		wantErr string
	}{
		{"missing", func(*testing.T, string, string) {}, nil, 0o600, ""},
		{"regular", func(t *testing.T, dir, _ string) {
			must(t, os.WriteFile(filepath.Join(dir, "f"), []byte("a much longer old content"), 0o644))
		}, nil, 0o644, ""},
		{"link outside", func(t *testing.T, dir, outside string) {
			must(t, os.Symlink(outside, filepath.Join(dir, "f")))
		}, &Replaced{File: "f", Target: "OUTSIDE"}, 0o600, ""},
		{"link inside", func(t *testing.T, dir, _ string) {
			must(t, os.Symlink("other", filepath.Join(dir, "f")))
		}, &Replaced{File: "f", Target: "other"}, 0o600, ""},
		{"broken link", func(t *testing.T, dir, _ string) {
			must(t, os.Symlink("nowhere", filepath.Join(dir, "f")))
		}, &Replaced{File: "f", Target: "nowhere"}, 0o600, ""},
		{"link to itself", func(t *testing.T, dir, _ string) {
			must(t, os.Symlink("f", filepath.Join(dir, "f")))
		}, &Replaced{File: "f", Target: "f"}, 0o600, ""},
		{"FIFO", func(t *testing.T, dir, _ string) {
			must(t, syscall.Mkfifo(filepath.Join(dir, "f"), 0o600))
		}, &Replaced{File: "f"}, 0o600, ""},
		{"directory", func(t *testing.T, dir, _ string) {
			must(t, os.Mkdir(filepath.Join(dir, "f"), 0o755))
		}, nil, 0, "is a directory"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base := t.TempDir()
			dir, outside := filepath.Join(base, "stack"), filepath.Join(base, "outside")
			must(t, os.Mkdir(dir, 0o755))
			must(t, os.WriteFile(outside, []byte("outside"), 0o644))
			must(t, os.WriteFile(filepath.Join(dir, "other"), []byte("other"), 0o644))
			tt.plant(t, dir, outside)
			root, err := os.OpenRoot(dir)
			must(t, err)
			defer root.Close()

			got, err := WriteFile(root, "f", []byte(content), 0o600)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error %v, want %q", err, tt.wantErr)
				}
				return
			}
			must(t, err)
			if tt.want != nil && tt.want.Target == "OUTSIDE" {
				tt.want.Target = outside
			}
			if (got == nil) != (tt.want == nil) || got != nil && *got != *tt.want {
				t.Errorf("replaced %+v, want %+v", got, tt.want)
			}
			fi, err := os.Lstat(filepath.Join(dir, "f"))
			must(t, err)
			if !fi.Mode().IsRegular() || fi.Mode().Perm() != tt.mode {
				t.Errorf("mode %v, want a regular file with %v", fi.Mode(), tt.mode)
			}
			for p, want := range map[string]string{filepath.Join(dir, "f"): content, outside: "outside", filepath.Join(dir, "other"): "other"} {
				if b, err := os.ReadFile(p); err != nil || string(b) != want {
					t.Errorf("%s holds %q (%v), want %q", filepath.Base(p), b, err, want)
				}
			}
			if left, _ := filepath.Glob(filepath.Join(dir, TempPrefix+"*")); len(left) > 0 {
				t.Errorf("left behind: %v", left)
			}
		})
	}
}

// A second name of the file stands for a container's mount of the single
// file: both keep showing one inode.
func TestWriteFileKeepsTheInode(t *testing.T) {
	dir := t.TempDir()
	must(t, os.WriteFile(filepath.Join(dir, "f"), []byte("old"), 0o640))
	must(t, os.Link(filepath.Join(dir, "f"), filepath.Join(dir, "mounted")))
	root, err := os.OpenRoot(dir)
	must(t, err)
	defer root.Close()
	if _, err := WriteFile(root, "f", []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "mounted")); string(b) != "new" {
		t.Errorf("the mounted file holds %q", b)
	}
}

// A FIFO in place of the directory, or a link to one, fails the write
// instead of blocking it.
func TestWriteFileBelowAFIFO(t *testing.T) {
	dir := t.TempDir()
	must(t, syscall.Mkfifo(filepath.Join(dir, "p"), 0o600))
	must(t, os.Symlink("p", filepath.Join(dir, "l")))
	root, err := os.OpenRoot(dir)
	must(t, err)
	defer root.Close()
	for _, name := range []string{"p/f", "l/f"} {
		done := make(chan error, 1)
		go func() {
			_, err := WriteFile(root, name, []byte("new"), 0o600)
			done <- err
		}()
		select {
		case err := <-done:
			if err == nil {
				t.Errorf("%s: no error", name)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: the write blocks", name)
		}
	}
}

// An entry that alternates between a file and a link is never written
// through.
func TestWriteFileUnderASwap(t *testing.T) {
	base := t.TempDir()
	dir, outside := filepath.Join(base, "stack"), filepath.Join(base, "outside")
	must(t, os.Mkdir(dir, 0o755))
	must(t, os.WriteFile(outside, []byte("outside"), 0o644))
	root, err := os.OpenRoot(dir)
	must(t, err)
	defer root.Close()
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		file, link, f := filepath.Join(dir, "file"), filepath.Join(dir, "link"), filepath.Join(dir, "f")
		for {
			select {
			case <-stop:
				return
			default:
			}
			_ = os.WriteFile(file, nil, 0o644)
			_ = os.Rename(file, f)
			_ = os.Symlink(outside, link)
			_ = os.Rename(link, f)
		}
	})
	for end := time.Now().Add(300 * time.Millisecond); time.Now().Before(end); {
		// Running out of attempts is fine here, writing outside is not.
		_, _ = WriteFile(root, "f", []byte("new"), 0o600)
	}
	close(stop)
	wg.Wait()
	if b, _ := os.ReadFile(outside); string(b) != "outside" {
		t.Errorf("the outside file holds %q", b)
	}
}

func TestReplacedTargetIsPrintable(t *testing.T) {
	dir := t.TempDir()
	must(t, os.Symlink("a\n\x1b[31mb"+strings.Repeat("x", 300), filepath.Join(dir, "f")))
	root, err := os.OpenRoot(dir)
	must(t, err)
	defer root.Close()
	got := Link(root, "f")
	if got == nil || strings.ContainsAny(got.Target, "\n\x1b") || len([]rune(got.Target)) != maxShown+1 {
		t.Errorf("target %+v", got)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
