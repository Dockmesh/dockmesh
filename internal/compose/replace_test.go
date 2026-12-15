package compose

import (
	"reflect"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
)

func TestBindTarget(t *testing.T) {
	tests := []struct{ in, want string }{
		{"vol:/data", "/data"},
		{"/srv:/srv:ro", "/srv"},
		{"a:/x:rw", "/x"},
		{`C:\data:/data`, "/data"},
		{"bogus", ""},
	}
	for _, tt := range tests {
		if got := bindTarget(tt.in); got != tt.want {
			t.Errorf("bindTarget(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestCarryVolumes(t *testing.T) {
	old := []container.MountPoint{
		{Type: mount.TypeVolume, Name: "3f9a", Destination: "/data", RW: true},
		{Type: mount.TypeVolume, Name: "named", Destination: "/named", RW: true},
		{Type: mount.TypeVolume, Name: "c0de", Destination: "/compose-anon", RW: true},
		{Type: mount.TypeVolume, Name: "ro", Destination: "/ro", RW: false},
		{Type: mount.TypeBind, Source: "/srv/x", Destination: "/bind", RW: true},
		{Type: mount.TypeVolume, Name: "replaced", Destination: "/explicit", RW: true},
	}
	cfg := &container.Config{Volumes: map[string]struct{}{"/data": {}}}
	hostCfg := &container.HostConfig{
		Binds: []string{"named:/named", "/srv/x:/bind:ro"},
		Mounts: []mount.Mount{
			{Type: mount.TypeVolume, Target: "/compose-anon"},
			{Type: mount.TypeVolume, Source: "fresh", Target: "/explicit"},
		},
	}
	CarryVolumes(old, cfg, hostCfg)

	want := []mount.Mount{
		{Type: mount.TypeVolume, Source: "c0de", Target: "/compose-anon"},
		{Type: mount.TypeVolume, Source: "fresh", Target: "/explicit"},
		{Type: mount.TypeVolume, Source: "3f9a", Target: "/data"},
		{Type: mount.TypeVolume, Source: "ro", Target: "/ro", ReadOnly: true},
	}
	if !reflect.DeepEqual(hostCfg.Mounts, want) {
		t.Fatalf("mounts:\n got %+v\nwant %+v", hostCfg.Mounts, want)
	}
	if _, ok := cfg.Volumes["/data"]; ok {
		t.Fatal("/data still declared as a fresh anonymous volume")
	}
}
