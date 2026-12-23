package convert

import (
	"maps"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"
	"gopkg.in/yaml.v3"
)

func TestFromContainersTunnelLabels(t *testing.T) {
	const target, ports = "dockmesh.tunnel", "dockmesh.tunnel.ports"
	for _, tc := range []struct {
		name         string
		labels       map[string]string
		image        map[string]string // nil: can't be read
		want         map[string]string
		notes        []string
		imageNotRead bool
	}{
		{name: "set on the container", labels: map[string]string{target: "true", ports: "8080"}, image: map[string]string{},
			want: map[string]string{target: "true", ports: "8080"}},
		{name: "from the image", labels: map[string]string{target: "true", ports: "8080"}, image: map[string]string{target: "true", ports: "8080"},
			notes: []string{ports + "=8080 left out", target + "=true left out"}},
		{name: "the container changes the image's value", labels: map[string]string{target: "true", ports: "9000"}, image: map[string]string{target: "true", ports: "8080"},
			want: map[string]string{ports: "9000"}, notes: []string{target + "=true left out"}},
		{name: "image can't be read", labels: map[string]string{target: "true"},
			notes: []string{target + "=true left out, because the image could not be read"}},
		{name: "no tunnel label", labels: map[string]string{"dockmesh.managed": "true"}, imageNotRead: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.labels["com.docker.compose.service"] = "web"
			asked := false
			res, err := FromContainers("shop", []container.InspectResponse{{
				Name: "/shop-web-1", Image: "sha256:1",
				Config: &container.Config{Image: "web:1", Labels: tc.labels},
			}}, func(id string) map[string]string {
				asked = true
				if id != "sha256:1" {
					t.Errorf("asked about image %q", id)
				}
				return tc.image
			})
			if err != nil {
				t.Fatal(err)
			}
			var p composeProject
			if err := yaml.Unmarshal([]byte(res.YAML), &p); err != nil {
				t.Fatal(err)
			}
			if got := p.Services["web"].Labels; !maps.Equal(got, tc.want) {
				t.Errorf("labels %v, want %v", got, tc.want)
			}
			if len(res.Warnings) != len(tc.notes) {
				t.Fatalf("warnings %q, want %q", res.Warnings, tc.notes)
			}
			for i, n := range tc.notes {
				if !strings.Contains(res.Warnings[i], n) {
					t.Errorf("warning %q lacks %q", res.Warnings[i], n)
				}
			}
			if asked == tc.imageNotRead {
				t.Errorf("image read = %v", asked)
			}
		})
	}
}
