package host

import (
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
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
