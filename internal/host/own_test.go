package host

import (
	"slices"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"

	"github.com/dockmesh/dockmesh/internal/compose"
)

func TestFindOwnVolumes(t *testing.T) {
	cs := []container.Summary{
		{ID: "u1", Image: "postgres:17", Mounts: []container.MountPoint{{Type: mount.TypeVolume, Name: "app-db"}}},
		{ID: "s1", Image: "ghcr.io/dockmesh/dockmesh:0.5.0", Mounts: []container.MountPoint{
			{Type: mount.TypeVolume, Name: "dockmesh_data"},
			{Type: mount.TypeBind, Name: "", Source: "/var/run/docker.sock"},
		}},
		{ID: "h1", Image: "alpine", Labels: map[string]string{"dockmesh.component": "volume-browse-helper"}, Mounts: []container.MountPoint{
			{Type: mount.TypeVolume, Name: "app-db"},
		}},
		{ID: "p1", Image: "caddy:2", Labels: map[string]string{"dockmesh.component": "proxy"}, Mounts: []container.MountPoint{
			{Type: mount.TypeVolume, Name: "custom-caddy"},
		}},
	}
	for _, tt := range []struct {
		volume string
		want   bool
	}{
		{"dockmesh_data", true},
		{"custom-caddy", true},
		{"app-db", false},
		{"unused", false},
	} {
		if got := FindOwnVolumes("local", cs).Has(tt.volume); got != tt.want {
			t.Errorf("%s: %v, want %v", tt.volume, got, tt.want)
		}
	}
}

// A mount reaches an own volume by its name, by its directory on the host
// or through another container's mounts.
func TestOwnVolumesIn(t *testing.T) {
	const dir = "/var/lib/docker/volumes/state/_data"
	set := FindOwnVolumes("local", []container.Summary{
		{ID: "server1", Image: OwnImagePrefix + "dockmesh:1", Mounts: []container.MountPoint{{Type: mount.TypeVolume, Name: "state", Source: dir}}},
		{ID: "reader1", Names: []string{"/reader"}, Image: "alpine", Mounts: []container.MountPoint{{Type: mount.TypeVolume, Name: "state", Source: dir}}},
		{ID: "binder1", Names: []string{"/binder"}, Image: "alpine", Mounts: []container.MountPoint{{Type: mount.TypeBind, Source: dir + "/keys"}}},
		{ID: "plain1", Names: []string{"/plain"}, Image: "alpine", Mounts: []container.MountPoint{{Type: mount.TypeVolume, Name: "app"}}},
	})
	for _, tt := range []struct {
		name string
		m    compose.Mounts
		want []string
	}{
		{"nothing", compose.Mounts{}, nil},
		{"by name", compose.Mounts{Volumes: []string{"app", "state"}}, []string{"state"}},
		{"known name nobody mounts", compose.Mounts{Volumes: []string{"dockmesh-caddy-data"}}, []string{"dockmesh-caddy-data"}},
		{"its directory", compose.Mounts{Paths: []string{dir}}, []string{"state"}},
		{"the directory above", compose.Mounts{Paths: []string{"/var/lib/docker/volumes/state/"}}, []string{"state"}},
		{"a file in it", compose.Mounts{Paths: []string{dir + "/../_data/secret.key"}}, []string{"state"}},
		{"the directory of a known name", compose.Mounts{Paths: []string{"/srv/docker/volumes/dockmesh-agent/_data"}}, []string{"dockmesh-agent"}},
		{"a longer name", compose.Mounts{Volumes: []string{"state2"}, Paths: []string{"/var/lib/docker/volumes/state2/_data"}}, nil},
		{"container by name", compose.Mounts{Containers: []string{"reader"}}, []string{"state"}},
		{"container by short ID", compose.Mounts{Containers: []string{"bind"}}, []string{"state"}},
		{"ordinary container", compose.Mounts{Containers: []string{"plain"}}, nil},
	} {
		if got := set.In(tt.m); !slices.Equal(got, tt.want) {
			t.Errorf("%s: %v, want %v", tt.name, got, tt.want)
		}
	}
}
