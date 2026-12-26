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
		{"nfs", map[string]string{"type": "nfs", "o": "addr=10.0.0.1,rw", "device": ":/export"}, nil},
		{"overlay", map[string]string{"type": "overlay", "device": "overlay", "o": "lowerdir=/a:/b,upperdir=/u,workdir=/w"}, []string{"/a", "/b", "/u", "/w"}},
	} {
		if got := VolumePaths(tt.opts); !slices.Equal(got, tt.want) {
			t.Errorf("%s: %q, want %q", tt.name, got, tt.want)
		}
	}
}
