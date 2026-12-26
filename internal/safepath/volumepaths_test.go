package safepath

import (
	"slices"
	"testing"
)

func TestVolumePaths(t *testing.T) {
	for _, tt := range []struct {
		name string
		opts map[string]string
		want []string
	}{
		{"none", nil, nil},
		{"bind", map[string]string{"type": "none", "o": "bind", "device": "/srv/x/"}, []string{"/srv/x"}},
		{"bind without a type", map[string]string{"o": "rbind,ro", "device": "/srv/x"}, []string{"/srv/x"}},
		{"nfs", map[string]string{"type": "nfs", "o": "addr=10.0.0.1,rw", "device": ":/export/"}, []string{"nfs:/export"}},
		{"nfs without the slash", map[string]string{"type": "nfs4", "device": "[fd00::1]:export"}, []string{"nfs:/export"}},
		{"cifs", map[string]string{"type": "cifs", "device": "//10.0.0.1/Share/dir/"}, []string{"/10.0.0.1/Share/dir", "cifs:/share/dir"}},
		{"cifs encoded", map[string]string{"type": "cifs", "device": "//nas/sh%61re"}, []string{"/nas/sh%61re", "cifs:/share"}},
		{"nfs export with a bracket", map[string]string{"type": "nfs", "device": "nas:/a]b"}, []string{"nfs:/a]b"}},
		{"relative bind", map[string]string{"type": "none", "o": "bind,rw", "device": "../var/lib/x"}, []string{"/../var/lib/x"}},
		{"relative overlay layer", map[string]string{"type": "overlay", "device": "overlay", "o": "lowerdir=srv/a:/b"}, []string{"/srv/a", "/b"}},
		{"relative bind with a colon", map[string]string{"type": "none", "o": "bind", "device": "sys/pci0000:00/x"}, []string{"/sys/pci0000:00/x"}},
		{"bind of a single word", map[string]string{"type": "none", "o": "ro, rbind", "device": "srv"}, []string{"/srv"}},
		{"parent of a symlink", map[string]string{"type": "none", "o": "bind", "device": "/var/run/../var/lib/x"}, []string{"/var/run/../var/lib/x"}},
		{"tmpfs", map[string]string{"type": "tmpfs", "device": "tmpfs", "o": "size=1m"}, nil},
		{"bind called nfs", map[string]string{"type": "nfs", "o": "bind", "device": "/srv/x"}, []string{"/srv/x"}},
		{"bind called cifs", map[string]string{"type": "cifs", "o": "bind", "device": "/srv/x"}, []string{"/srv/x", "cifs:/x"}},
		{"nfs with the server in the device", map[string]string{"type": "nfs4", "device": "nas:/export"}, []string{"nfs:/export"}},
		{"overlay", map[string]string{"type": "overlay", "device": "overlay", "o": "lowerdir=/a:/b,upperdir=/u,workdir=/w"}, []string{"/a", "/b", "/u", "/w"}},
		{"escaped overlay layer", map[string]string{"type": "overlay", "o": `lowerdir=/a/st\ate:/b`}, []string{"/a/state", "/b"}},
	} {
		if got := VolumePaths(tt.opts); !slices.Equal(got, tt.want) {
			t.Errorf("%s: %q, want %q", tt.name, got, tt.want)
		}
	}
}
