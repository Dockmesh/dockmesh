package compose

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestMountsOf(t *testing.T) {
	const yaml = `services:
  a:
    image: alpine
    volumes:
      - data:/d
      - named:/n
      - shared:/s:ro
      - /srv/x:/x
      - {type: tmpfs, target: /t}
    volumes_from: ["container:other:ro", "b"]
    configs: [conf]
  b:
    image: alpine
    volumes: [device:/v]
volumes:
  data: {}
  named: {name: state}
  shared: {external: true}
  device: {driver_opts: {type: none, o: bind, device: /srv/dev}}
configs:
  conf: {file: /srv/conf}
`
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	proj, err := LoadProject(context.Background(), dir, "app", "")
	if err != nil {
		t.Fatal(err)
	}
	m := MountsOf(proj)
	if want := []string{"app_data", "app_device", "shared", "state"}; !slices.Equal(m.Volumes, want) {
		t.Errorf("volumes %q, want %q", m.Volumes, want)
	}
	for _, p := range []string{"/srv/x", "/srv/dev", "/srv/conf"} {
		if !slices.Contains(m.Paths, filepath.FromSlash(p)) {
			t.Errorf("%s missing in %q", p, m.Paths)
		}
	}
	if !slices.Equal(m.Containers, []string{"other"}) {
		t.Errorf("containers %q", m.Containers)
	}
	if m.Empty() || !(Mounts{}).Empty() {
		t.Error("Empty")
	}
}
