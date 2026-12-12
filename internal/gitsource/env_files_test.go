package gitsource

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/dockmesh/dockmesh/internal/db/dbtest"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

// A sync records the env files it writes, so only a later edit by someone
// else counts as a change outside Dockmesh.
func TestSyncRecordsConfirmedEnvFiles(t *testing.T) {
	clone := t.TempDir()
	write := func(dir, name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(clone, "compose.yaml", "services:\n  web:\n    image: nginx\n    env_file: app.env\n")
	write(clone, "app.env", "A=1\n")
	database, err := dbtest.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	mgr, err := stacks.NewManager(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { mgr.Close() })
	mgr.SetSumStore(stacks.NewSumStore(database))
	s := &Service{stacks: mgr}
	sync := func(first bool) {
		t.Helper()
		if _, _, _, err := s.copyIntoStack(clone, ".", "web", first); err != nil {
			t.Fatal(err)
		}
	}
	dir, err := mgr.Dir("web")
	if err != nil {
		t.Fatal(err)
	}
	read := func() *stacks.Snapshot {
		t.Helper()
		snap, err := mgr.Snapshot("web")
		if err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(filepath.Join(dir, "app.env"))
		if err != nil {
			t.Fatal(err)
		}
		if err := mgr.AddEnvFiles(snap, map[string]stacks.EnvFile{"app.env": {Content: b}}); err != nil {
			t.Fatal(err)
		}
		return snap
	}

	sync(true)
	snap := read()
	if !slices.Equal(snap.Changed, []string{"app.env"}) {
		t.Fatalf("a file nobody confirmed: changed %v", snap.Changed)
	}
	if err := mgr.AcceptSnapshot(t.Context(), snap); err != nil {
		t.Fatal(err)
	}
	write(clone, "app.env", "A=2\n")
	for range 2 {
		sync(false)
		if c := read().Changed; len(c) != 0 {
			t.Fatalf("changed after a sync: %v", c)
		}
	}
	write(dir, "app.env", "A=3\n")
	if c := read().Changed; !slices.Equal(c, []string{"app.env"}) {
		t.Fatalf("changed after an edit: %v", c)
	}
}
