package deploy

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/db/dbtest"
	"github.com/dockmesh/dockmesh/internal/globalenv"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

// A file the stack reads besides compose.yaml counts as changed until it
// was confirmed, and again whenever it changes outside Dockmesh, for
// example through a container that mounts the stack folder.
func TestReferencedFilesNeedConfirmation(t *testing.T) {
	ctx := t.Context()
	database, err := dbtest.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	m, err := stacks.NewManager(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	m.SetSumStore(stacks.NewSumStore(database))
	if _, err := m.Create("app", "services:\n  web:\n    image: busybox\n    env_file: ${ENV_FILE}\n", ""); err != nil {
		t.Fatal(err)
	}
	dir, _ := m.Dir("app")
	write := func(content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "db.env"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	globals := func(context.Context) ([]globalenv.Var, error) {
		return []globalenv.Var{{Key: "ENV_FILE", Value: "db.env"}}, nil
	}
	snapshot := func() *stacks.Snapshot {
		t.Helper()
		snap, err := m.Snapshot("app")
		if err != nil {
			t.Fatal(err)
		}
		if err := AddReferencedFiles(ctx, globals, m, snap, []byte(snap.Detail.Compose), "", nil); err != nil {
			t.Fatal(err)
		}
		return snap
	}

	write("PW=one\n")
	snap := snapshot()
	if !slices.Equal(snap.Changed, []string{"db.env"}) {
		t.Fatalf("a new file: changed %v", snap.Changed)
	}
	if got := string(compose.StackFilesOf(WithSnapshotFiles(ctx, snap))["db.env"]); got != "PW=one\n" {
		t.Errorf("the deploy gets %q", got)
	}
	if err := m.AcceptSnapshot(ctx, snap); err != nil {
		t.Fatal(err)
	}
	if snap := snapshot(); len(snap.Changed) != 0 {
		t.Errorf("after the confirmation: changed %v", snap.Changed)
	}
	write("PW=two\n")
	if snap := snapshot(); !slices.Equal(snap.Changed, []string{"db.env"}) {
		t.Errorf("changed outside: changed %v", snap.Changed)
	}
}

// A link the containers mount needs a confirmation also when the load
// refuses an optional file, which a deploy goes on without.
func TestMountedLinkNextToARefusedFile(t *testing.T) {
	database, err := dbtest.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	m, err := stacks.NewManager(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	m.SetSumStore(stacks.NewSumStore(database))
	if _, err := m.Create("app", "services:\n  web:\n    image: busybox\n    volumes: [\"./conf:/c\"]\n    env_file: [{path: ./opt.env, required: false}]\n", ""); err != nil {
		t.Fatal(err)
	}
	dir, _ := m.Dir("app")
	for name, target := range map[string]string{"conf": t.TempDir(), "opt.env": "/etc/hostname"} {
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	snap, err := m.Snapshot("app")
	if err != nil {
		t.Fatal(err)
	}
	if err := AddReferencedFiles(t.Context(), nil, m, snap, []byte(snap.Detail.Compose), "", nil); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(snap.Changed, []string{"conf"}) {
		t.Errorf("changed %v", snap.Changed)
	}
}
