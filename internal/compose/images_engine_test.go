package compose

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/moby/moby/client"

	"github.com/dockmesh/dockmesh/internal/envfile"
)

const imagesFile = `services:
  web:
    image: app:1
    platform: linux/amd64
    volumes: [{type: image, source: "${REG}/assets:1", target: /a}, "/srv:/srv"]
    pre_start: [{command: a, image: "${REG}/hook:1"}, {command: b}]
`

func TestNeededImages(t *testing.T) {
	proj := project(t, strings.ReplaceAll(imagesFile, "${REG}", "reg"))
	for engine, want := range map[Engine][]string{
		EngineClassic: {"app:1"},
		EngineCompose: {"app:1 linux/amd64", "reg/assets:1", "reg/hook:1 linux/amd64"},
	} {
		var got []string
		for _, img := range neededImages(proj, []string{"web"}, engine) {
			got = append(got, strings.TrimSpace(img.ref+" "+img.platform))
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: %q, want %q", engine, got, want)
		}
	}
}

func TestSharedImageIsPulledAlwaysWhenOneServiceAsks(t *testing.T) {
	proj := project(t, "services: {a: {image: x}, b: {image: x, pull_policy: always}}\n")
	got := neededImages(proj, []string{"a", "b"}, EngineCompose)
	if len(got) != 1 || !got[0].always {
		t.Errorf("needed images %+v", got)
	}
}

// The agent gets the credentials for exactly these images.
func TestImagesOfHooksAndMounts(t *testing.T) {
	got := ImagesOf(imagesFile, "REG=reg", envfile.Compose)
	if want := []string{"app:1", "reg/assets:1", "reg/hook:1"}; !slices.Equal(got, want) {
		t.Errorf("%q, want %q", got, want)
	}
}

type pullCounter struct {
	client.APIClient
	pulls int
}

func (c *pullCounter) ImagePull(context.Context, string, client.ImagePullOptions) (client.ImagePullResponse, error) {
	c.pulls++
	return nil, errors.New("pulled")
}

// The library would use credentials of the account Dockmesh runs as.
func TestLibraryNeverPulls(t *testing.T) {
	docker := &pullCounter{}
	var api client.APIClient = &stackView{APIClient: docker}
	if _, err := api.ImagePull(t.Context(), "x", client.ImagePullOptions{RegistryAuth: "secret"}); err == nil || docker.pulls != 0 {
		t.Errorf("a pull of the library reached Docker %d times, err %v", docker.pulls, err)
	}
}
