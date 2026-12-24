package deploy

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/dockmesh/dockmesh/internal/db/dbtest"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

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
	if err := AddMountLinks(t.Context(), nil, m, snap, snap.Detail.Compose, ""); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(snap.Changed, []string{"conf"}) {
		t.Errorf("changed %v", snap.Changed)
	}
}

// The links are those of the compose file a deploy uses, such as an earlier
// one of a rollback, merged with the override.
func TestMountLinksOfTheDeployedFiles(t *testing.T) {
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
	const plain, mounts = "services: {web: {image: x}}\n", "services: {web: {image: x, volumes: ['./conf:/c']}}\n"
	if _, err := m.Create("app", plain, ""); err != nil {
		t.Fatal(err)
	}
	dir, _ := m.Dir("app")
	if err := os.WriteFile(filepath.Join(dir, "compose.prod.yaml"), []byte(mounts), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.AcceptExternal(t.Context(), "app"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(dir, "conf")); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name, base, override string
		want                 []string
	}{
		{"current file", plain, "", nil},
		{"earlier file", mounts, "", []string{"conf"}},
		{"override", plain, "prod", []string{"conf"}},
	} {
		snap, err := m.Snapshot("app")
		if err != nil {
			t.Fatal(err)
		}
		if err := AddMountLinks(t.Context(), nil, m, snap, tt.base, tt.override); err != nil || !slices.Equal(snap.Changed, tt.want) {
			t.Errorf("%s: changed %v (%v), want %v", tt.name, snap.Changed, err, tt.want)
		}
	}
	snap, err := m.Snapshot("app")
	if err != nil {
		t.Fatal(err)
	}
	if err := AddMountLinks(t.Context(), nil, m, snap, plain, "missing"); err == nil {
		t.Error("an override that can't be read passed")
	}
}
