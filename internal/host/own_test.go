package host

import (
	"slices"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/volume"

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

// Docker takes a full ID before a name, and a name before the start of an
// ID. A container behind the one it takes counts too.
func TestOwnVolumesContainerOrder(t *testing.T) {
	state := []container.MountPoint{{Type: mount.TypeVolume, Name: "state"}}
	set := FindOwnVolumes("local", []container.Summary{
		{ID: "decoy", Names: []string{"/abc123"}, Image: "alpine"},
		{ID: "decoy2", Names: []string{"/abc12"}, Image: "alpine"},
		{ID: "abc999", Names: []string{"/other"}, Image: "alpine"},
		{ID: "abc123", Names: []string{"/server"}, Image: OwnImagePrefix + "dockmesh:1", Mounts: state},
	})
	for _, tt := range []struct {
		ref, id string
		own     bool
	}{
		{"abc123", "abc123", true},
		{"/server", "abc123", true},
		{"abc12", "decoy2", true},
		{"decoy2", "decoy2", false},
		{"dec", "", false},
		{"abc", "", true},
		{"", "", false},
		{"./server", "", false},
	} {
		id, own := set.Container(tt.ref)
		if id != tt.id || (len(own) > 0) != tt.own {
			t.Errorf("%q: %q %v", tt.ref, id, own)
		}
	}
}

// Other volumes and host paths reach the data of an own volume where its
// driver options lead.
func TestOwnVolumeWithDriverOptions(t *testing.T) {
	set := FindOwnVolumes("local", []container.Summary{
		{ID: "s", Image: OwnImagePrefix + "dockmesh:1", Mounts: []container.MountPoint{
			{Type: mount.TypeVolume, Name: "state", Source: "/var/lib/docker/volumes/state/_data"},
			{Type: mount.TypeVolume, Name: "share", Source: "/var/lib/docker/volumes/share/_data"},
		}},
	})
	bind := func(name, dir string) volume.Volume {
		return volume.Volume{Name: name, Options: map[string]string{"type": "none", "o": "bind", "device": dir}}
	}
	nfs := func(name, addr, export string) volume.Volume {
		return volume.Volume{Name: name, Options: map[string]string{"type": "nfs", "o": "addr=" + addr, "device": ":" + export}}
	}
	set.addAliases([]volume.Volume{
		bind("second", "/srv/dm"), bind("deeper", "/srv/dm/keys"), bind("state", "/srv/dm"), bind("app", "/srv/app"),
		nfs("share", "nas", "/export/dm"), nfs("share2", "10.0.0.1", "/export/dm/"), nfs("app-share", "nas", "/export/app"),
	})
	for _, tt := range []struct {
		m    compose.Mounts
		want []string
	}{
		{compose.Mounts{Paths: []string{"/srv/dm"}}, []string{"state"}},
		{compose.Mounts{Volumes: []string{"second"}}, []string{"state"}},
		{compose.Mounts{Volumes: []string{"deeper"}}, []string{"state"}},
		{compose.Mounts{Volumes: []string{"share2"}}, []string{"share"}},
		{compose.Mounts{Volumes: []string{"app", "app-share"}, Paths: []string{"/srv/dm2"}}, nil},
		// /var/run is a symlink to /run.
		{compose.Mounts{Paths: []string{"/var/run/../var/lib/docker/volumes/state/_data"}}, []string{"state"}},
		{compose.Mounts{Paths: []string{"/var/run/../var/lib/docker/volumes/state/_data/../_data"}}, []string{"state"}},
		{compose.Mounts{Paths: []string{"/var/run/../var/lib/docker/volumes/state/_data/stacks/../."}}, []string{"state"}},
		{compose.Mounts{Paths: []string{"/x/../../var/lib/docker/volumes/state/_data/stacks/../stacks"}}, []string{"state"}},
		{compose.Mounts{Paths: []string{"/x/link/../volumes/state"}}, []string{"state"}},
		{compose.Mounts{Paths: []string{"/x/link/../volumes/dockmesh-agent/_data"}}, []string{"dockmesh-agent"}},
		{compose.Mounts{Paths: []string{"/srv/x/../dm/keys"}}, []string{"state"}},
		{compose.Mounts{Paths: []string{"/srv/x/../app", "/srv/dm/..", "/srv/x/../dm2"}}, nil},
	} {
		if got := set.In(tt.m); !slices.Equal(got, tt.want) {
			t.Errorf("%+v: %v, want %v", tt.m, got, tt.want)
		}
	}
}
