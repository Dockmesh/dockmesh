package main

import (
	"maps"
	"path/filepath"
	"testing"

	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/linkguard"
)

// The agent holds back links into its own data and into that of a server
// on the same machine.
func TestGuardOwnPaths(t *testing.T) {
	base := t.TempDir()
	t.Cleanup(func() {
		linkguard.Set(linkguard.Paths{})
		compose.SetMountLinkRecords(nil)
	})
	data, dirs := filepath.Join(base, "data"), stackDirs{current: filepath.Join(base, "stacks"), earlier: []string{filepath.Join(base, "old")}}
	guardOwnPaths(data, dirs)
	for path, want := range map[string]linkguard.Place{
		filepath.Join(data, "agent.db"):                 {Own: true},
		filepath.Join(defaultDataDir, "agent.db"):       {Own: true},
		"/etc/dockmesh/secrets.env":                     {Own: true},
		agentEnvFile:                                    {Own: true},
		filepath.Join(base, "stacks", "web", ".env"):    {Stack: "web", Rel: ".env"},
		filepath.Join(base, "old", "web", ".env"):       {Stack: "web", Rel: ".env"},
		filepath.Join(legacyDataDir, "stacks/web/.env"): {Own: true},
		filepath.Join(base, "shared", "app.env"):        {},
	} {
		if got := linkguard.Locate(path); got != want {
			t.Errorf("%s: %+v, want %+v", path, got, want)
		}
	}
}

func TestMountedLinksAreKept(t *testing.T) {
	dir := filepath.Join(t.TempDir(), stackLinksDir)
	if _, ok, err := (mountedLinks{dir}).Load("web"); ok || err != nil {
		t.Fatalf("before the first deploy: %v (%v)", ok, err)
	}
	want := map[string]string{"data": "/srv/data"}
	for _, links := range []map[string]string{{}, want} {
		if err := (mountedLinks{dir}).Save("web", links); err != nil {
			t.Fatal(err)
		}
		if got, ok, err := (mountedLinks{dir}).Load("web"); !ok || err != nil || !maps.Equal(got, links) {
			t.Errorf("read back %v %v (%v), want %v", got, ok, err, links)
		}
	}
	if err := removeStackJSON(dir, "web"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := (mountedLinks{dir}).Load("web"); ok {
		t.Error("kept after the stack was deleted")
	}
}
