//go:build unix

package main

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/dockmesh/dockmesh/internal/agents"
)

// The agent's copy of a stack lies in a directory its containers may have
// mounted: a sync replaces what they put in place of the files, also a
// link to another stack, and reports it.
func TestSyncStackReplacesPlantedEntries(t *testing.T) {
	for _, file := range []string{"compose.yaml", ".dockmesh.meta.json"} {
		for name, plant := range map[string]func(path, outside string) error{
			"link outside":       func(path, outside string) error { return os.Symlink(outside, path) },
			"link to a stack":    func(path, _ string) error { return os.Symlink("../other/compose.yaml", path) },
			"link in the folder": func(path, _ string) error { return os.Symlink("data", path) },
			"broken link":        func(path, _ string) error { return os.Symlink("nowhere", path) },
			"FIFO":               func(path, _ string) error { return syscall.Mkfifo(path, 0o600) },
		} {
			t.Run(file+"/"+name, func(t *testing.T) {
				base := t.TempDir()
				web, other := filepath.Join(base, "stacks", "web"), filepath.Join(base, "stacks", "other")
				outside := filepath.Join(base, "outside")
				keep := []string{outside, filepath.Join(other, "compose.yaml"), filepath.Join(web, "data")}
				for _, d := range []string{web, other} {
					if err := os.MkdirAll(d, 0o750); err != nil {
						t.Fatal(err)
					}
				}
				for _, p := range keep {
					if err := os.WriteFile(p, []byte("keep"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				if err := plant(filepath.Join(web, file), outside); err != nil {
					t.Fatal(err)
				}
				links, err := syncStack(dirsAt(base), agents.StackSyncReq{Name: "web", Compose: "new", Meta: "new"})
				if err != nil {
					t.Fatal(err)
				}
				if len(links) != 1 || links[0].File != file {
					t.Errorf("replaced links %v, want %s", links, file)
				}
				for _, p := range keep {
					if b, _ := os.ReadFile(p); string(b) != "keep" {
						t.Errorf("%s holds %q", p, b)
					}
				}
				if fi, err := os.Lstat(filepath.Join(web, file)); err != nil || !fi.Mode().IsRegular() {
					t.Errorf("%s is no regular file (%v)", file, err)
				}
				if b, _ := os.ReadFile(filepath.Join(web, file)); string(b) != "new" {
					t.Errorf("%s holds %q", file, b)
				}
			})
		}
	}
}
