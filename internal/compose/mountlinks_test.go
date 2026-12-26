package compose

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"

	composetypes "github.com/compose-spec/compose-go/v2/types"

	"github.com/dockmesh/dockmesh/internal/linkguard"
)

// mountFixture is a server's folder with the stacks web and other, and a
// folder of its own data.
func mountFixture(t *testing.T) (base, web string) {
	t.Helper()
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
	linkguard.Set(linkguard.Paths{StackRoots: []string{filepath.Join(base, "dm/stacks")}, Dirs: []string{filepath.Join(base, "dm")}})
	t.Cleanup(func() { linkguard.Set(linkguard.Paths{}) })
	return base, filepath.Join(base, "dm/stacks/web")
}

func relink(t *testing.T, target, link string) {
	t.Helper()
	_ = os.Remove(link)
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

func binding(web, src string) *composetypes.Project {
	return &composetypes.Project{WorkingDir: web, Services: composetypes.Services{"a": {ContainerSpec: composetypes.ContainerSpec{
		Volumes: []composetypes.ServiceVolumeConfig{{Type: composetypes.VolumeTypeBind, Source: src}},
	}}}}
}

func TestMountLinks(t *testing.T) {
	base, web := mountFixture(t)
	sock := filepath.Join(base, "run/docker.sock")
	if err := os.MkdirAll(filepath.Dir(sock), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	defer func(p []string) { enginePaths = p }(enginePaths)
	enginePaths = []string{sock}
	noHidden := func(string, string) (bool, error) { t.Error("asked Docker"); return true, nil }

	for _, tt := range []struct {
		target  string
		refused bool
	}{
		{"dm/data", true},
		{"dm/data/dockmesh.db", true},
		{"dm/data/not-there-yet", true},
		{"dm", true},
		{"dm/stacks", true},
		{"dm/stacks/other", true},
		{"dm/stacks/other/.env", true},
		{"dm/stacks/other/data", true},
		{"dm/stacks/other/data/f", true},
		{"dm/stacks/other/missing", true},
		{".", true},
		{"run/docker.sock", true},
		{"run", true},
		{"dm/stacks/web/own", false},
		{"shared", false},
		{"missing", false},
	} {
		link := filepath.Join(web, "l")
		relink(t, filepath.Join(base, tt.target), link)
		for kind, proj := range map[string]*composetypes.Project{
			"bind":   binding(web, link),
			"config": {WorkingDir: web, Configs: composetypes.Configs{"c": {File: link}}},
			"secret": {WorkingDir: web, Secrets: composetypes.Secrets{"s": {File: link}}},
			"volume": {WorkingDir: web, Volumes: composetypes.Volumes{"v": {DriverOpts: map[string]string{"type": "none", "o": "bind", "device": link}}}},
		} {
			if _, _, err := judgeMountLinks(proj, noHidden); errors.Is(err, ErrComposeFileRef) != tt.refused || !tt.refused && err != nil {
				t.Errorf("%s through a link to %s: %v, want refused %v", kind, tt.target, err, tt.refused)
			}
		}
	}
	// A path the author wrote out is their choice.
	if _, _, err := judgeMountLinks(binding(web, filepath.Join(base, "dm/stacks/other")), noHidden); err != nil {
		t.Errorf("written out: %v", err)
	}
}

// Dockmesh often can't read a folder a container made, but Docker can. So
// a mount from there passes only when Docker says that no link is on the way.
func TestMountLinksInUnreadableFolder(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every folder")
	}
	base, web := mountFixture(t)
	priv := filepath.Join(web, "priv")
	if err := os.Mkdir(priv, 0o700); err != nil {
		t.Fatal(err)
	}
	relink(t, filepath.Join(base, "dm/stacks/other/.env"), filepath.Join(priv, "x"))
	relink(t, "priv/x", filepath.Join(web, "conf"))
	if err := os.Chmod(priv, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(priv, 0o700) })
	for _, through := range []bool{true, false} {
		asked := ""
		_, _, err := judgeMountLinks(binding(web, filepath.Join(web, "conf")), func(_, rel string) (bool, error) {
			asked = rel
			return through, nil
		})
		if errors.Is(err, ErrComposeFileRef) != through || asked != "priv/x" {
			t.Errorf("link %v: %v, asked about %q", through, err, asked)
		}
	}
	if _, _, err := judgeMountLinks(binding(web, filepath.Join(web, "conf")), func(string, string) (bool, error) { return false, errors.New("no Docker") }); err == nil {
		t.Error("passed without an answer")
	}

	// A rest that climbs is another file for Docker than for whoever reads
	// the path.
	relink(t, "priv/x/../.env", filepath.Join(web, "conf"))
	if _, _, err := judgeMountLinks(binding(web, filepath.Join(web, "conf")), func(string, string) (bool, error) { return false, nil }); !errors.Is(err, ErrComposeFileRef) {
		t.Errorf("climbs behind an unreadable folder: %v", err)
	}

	// Behind an unreadable folder outside there can be another link.
	data := filepath.Join(base, "shared")
	if err := os.Chmod(data, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(data, 0o755) })
	relink(t, filepath.Join(data, "keys/x"), filepath.Join(web, "conf"))
	if _, _, err := judgeMountLinks(binding(web, filepath.Join(web, "conf")), nil); !errors.Is(err, ErrComposeFileRef) {
		t.Errorf("into an unreadable folder: %v", err)
	}
}

type memLinks map[string]map[string]string

func (m memLinks) Load(stack string) (map[string]string, bool, error) {
	l, ok := m[stack]
	return l, ok, nil
}
func (m memLinks) Save(stack string, links map[string]string) error {
	m[stack] = maps.Clone(links)
	return nil
}

// Where nobody can be asked, only the links of the first deploy are used.
func TestMountLinksAreRecorded(t *testing.T) {
	base, web := mountFixture(t)
	mem := memLinks{}
	SetMountLinkRecords(mem)
	t.Cleanup(func() { SetMountLinkRecords(nil) })
	link := filepath.Join(web, "l")
	deploy := func(want bool) {
		t.Helper()
		if _, err := mountLinks(t.Context(), nil, binding(web, link)); errors.Is(err, ErrComposeFileRef) == want || want && err != nil {
			t.Errorf("deploy: %v, want ok %v", err, want)
		}
	}
	relink(t, filepath.Join(base, "shared"), link)
	if err := checkMountLinks(t.Context(), nil, binding(web, link)); err != nil || len(mem) != 0 {
		t.Errorf("a check before the first deploy: %v, recorded %v", err, mem)
	}
	if first, err := mountLinks(t.Context(), nil, binding(web, link)); err != nil || len(first) != 1 {
		t.Errorf("the first deploy says %v (%v)", first, err)
	}
	if again, err := mountLinks(t.Context(), nil, binding(web, link)); err != nil || len(again) != 0 {
		t.Errorf("the next deploy says %v (%v)", again, err)
	}
	relink(t, filepath.Join(base, "shared/f"), link)
	deploy(false)
	deploy(false)
	relink(t, filepath.Join(base, "shared"), link)
	deploy(true)

	delete(mem, "web")
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	deploy(true)
	relink(t, filepath.Join(base, "shared"), link)
	deploy(false)
}

// Every way to a new container looks at the mounts, an image update too.
func TestReplacingAServiceChecksMountLinks(t *testing.T) {
	base, web := mountFixture(t)
	link := filepath.Join(web, "l")
	relink(t, filepath.Join(base, "dm/stacks/other"), link)
	proj := binding(web, link)
	if err := checkBeforeReplace(t.Context(), nil, proj, proj.Services["a"]); !errors.Is(err, ErrComposeFileRef) {
		t.Errorf("replace: %v", err)
	}
	if _, _, _, _, err := ServiceContainerConfig(t.Context(), nil, proj, "a"); !errors.Is(err, ErrComposeFileRef) {
		t.Errorf("container config: %v", err)
	}
}

// A deploy loads a staging copy; the check still has to look at the links
// of the stack folder.
func TestMountLinksOfAStagedProject(t *testing.T) {
	base, web := mountFixture(t)
	relink(t, filepath.Join(base, "dm/data"), filepath.Join(web, "conf"))
	staged, cleanup, err := NewStagingDir("", "links-")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if err := os.WriteFile(filepath.Join(staged, "compose.yaml"), []byte("services: {a: {image: x, volumes: ['./conf:/c']}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	proj, err := LoadProject(t.Context(), staged, "web", "")
	if err != nil {
		t.Fatal(err)
	}
	RebaseStagedPaths(proj, staged, web)
	if err := checkMountLinks(t.Context(), nil, proj); !errors.Is(err, ErrComposeFileRef) {
		t.Errorf("a link to Dockmesh's own folder: %v", err)
	}
}

// A rollback with an override reads included files from the stack folder,
// but the compose file is the earlier one.
func TestStackMountLinksWithInclude(t *testing.T) {
	base, web := mountFixture(t)
	for _, l := range []string{"old", "new", "part/inc", "over"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(web, l)), 0o755); err != nil {
			t.Fatal(err)
		}
		relink(t, filepath.Join(base, "shared"), filepath.Join(web, l))
	}
	for f, content := range map[string]string{
		"compose.yaml":      "include: [part/inc.yaml]\nservices: {a: {image: x, volumes: ['./new:/c']}}\n",
		"compose.prod.yaml": "services: {a: {volumes: ['./over:/o']}}\n",
		"part/inc.yaml":     "services: {b: {image: x, volumes: ['./inc:/c']}}\n",
	} {
		if err := os.WriteFile(filepath.Join(web, f), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	earlier := []byte("include: [part/inc.yaml]\nservices: {a: {image: x, volumes: ['./old:/c']}}\n")
	links, err := StackMountLinks(t.Context(), web, "web", "", "prod", earlier)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, l := range links {
		got = append(got, l.File)
	}
	slices.Sort(got)
	if want := []string{"old", "over", "part/inc"}; !slices.Equal(got, want) {
		t.Errorf("links %v, want %v", got, want)
	}
}

func TestStackMountLinksRefusesAFIFOOverride(t *testing.T) {
	_, web := mountFixture(t)
	if err := syscall.Mkfifo(filepath.Join(web, "compose.prod.yaml"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := StackMountLinks(t.Context(), web, "web", "", "prod", []byte("services: {a: {image: x}}\n")); !errors.Is(err, ErrComposeFileRef) {
		t.Errorf("got %v", err)
	}
}
