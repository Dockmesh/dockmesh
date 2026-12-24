package compose

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	composetypes "github.com/compose-spec/compose-go/v2/types"

	"github.com/dockmesh/dockmesh/internal/linkguard"
)

func TestCheckMountLinks(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"dm/data/dockmesh.db", "dm/stacks/web/own/f", "dm/stacks/other/.env", "dm/stacks/other/data/f", "shared/f"} {
		p := filepath.Join(base, f)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	web := filepath.Join(base, "dm/stacks/web")
	linkguard.Set(linkguard.Paths{StackRoots: []string{filepath.Join(base, "dm/stacks")}, Dirs: []string{filepath.Join(base, "dm")}})
	t.Cleanup(func() { linkguard.Set(linkguard.Paths{}) })

	for _, tt := range []struct {
		target  string
		refused bool
	}{
		{"dm/data", true},
		{"dm/data/dockmesh.db", true},
		{"dm", true},
		{"dm/stacks", true},
		{"dm/stacks/other", true},
		{"dm/stacks/other/.env", true},
		{".", true},
		{"dm/stacks/other/data", false},
		{"dm/stacks/web/own", false},
		{"shared", false},
		{"missing", false},
	} {
		link := filepath.Join(web, "l")
		_ = os.Remove(link)
		if err := os.Symlink(filepath.Join(base, tt.target), link); err != nil {
			t.Fatal(err)
		}
		bind := []composetypes.ServiceVolumeConfig{{Type: composetypes.VolumeTypeBind, Source: link}}
		for kind, proj := range map[string]*composetypes.Project{
			"bind":   {Services: composetypes.Services{"a": {ContainerSpec: composetypes.ContainerSpec{Volumes: bind}}}},
			"config": {Configs: composetypes.Configs{"c": {File: link}}},
			"secret": {Secrets: composetypes.Secrets{"s": {File: link}}},
		} {
			proj.WorkingDir = web
			if err := checkMountLinks(proj); errors.Is(err, ErrComposeFileRef) != tt.refused || !tt.refused && err != nil {
				t.Errorf("%s to %s: %v, want refused %v", kind, tt.target, err, tt.refused)
			}
		}
	}
	// A path the author wrote is their choice.
	proj := &composetypes.Project{WorkingDir: web, Secrets: composetypes.Secrets{"s": {File: filepath.Join(base, "dm/stacks/other/.env")}}}
	if err := checkMountLinks(proj); err != nil {
		t.Errorf("a written path: %v", err)
	}
}
