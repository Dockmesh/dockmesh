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
		{"nfs with the server in the device", map[string]string{"type": "nfs4", "device": "nas:/export"}, []string{"nfs:/export"}},
		{"overlay", map[string]string{"type": "overlay", "device": "overlay", "o": "lowerdir=/a:/b,upperdir=/u,workdir=/w"}, []string{"/a", "/b", "/u", "/w"}},
		{"escaped overlay layer", map[string]string{"type": "overlay", "o": `lowerdir=/a/st\ate:/b`}, []string{"/a/state", "/b"}},
	} {
		if got := VolumePaths(tt.opts); !slices.Equal(got, tt.want) {
			t.Errorf("%s: %q, want %q", tt.name, got, tt.want)
		}
	}
}
