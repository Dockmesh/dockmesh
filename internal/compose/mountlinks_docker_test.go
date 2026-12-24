//go:build integration

package compose

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/moby/moby/client"
)

func TestLinkBelowAsksDocker(t *testing.T) {
	cli, err := client.New(client.FromEnv)
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	_, web := mountFixture(t)
	if err := os.MkdirAll(filepath.Join(web, "priv/dir"), 0o700); err != nil {
		t.Fatal(err)
	}
	relink(t, "/etc", filepath.Join(web, "priv/x"))
	for rel, want := range map[string]bool{"priv/dir": false, "priv/x": true, "priv/x/hosts": true, "priv/missing/x": false} {
		if got, err := linkBelow(t.Context(), cli, binding(web, web), web, rel); err != nil || got != want {
			t.Errorf("%s: %v (%v), want %v", rel, got, err, want)
		}
	}
}
