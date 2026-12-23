package backup

import (
	"context"
	"strings"
	"testing"

	"github.com/moby/moby/client"

	"github.com/dockmesh/dockmesh/internal/docker"
	"github.com/dockmesh/dockmesh/internal/docker/dockerfake"
)

func TestCancelledCreateLeavesNoHelper(t *testing.T) {
	for name, run := range map[string]func(context.Context, *docker.Client) error{
		"tar": func(ctx context.Context, dc *docker.Client) error {
			_, err := tarVolume(ctx, dc, "data")
			return err
		},
		"untar": func(ctx context.Context, dc *docker.Client) error {
			return untarVolume(ctx, dc, "data", strings.NewReader(""), false, 0)
		},
	} {
		t.Run(name, func(t *testing.T) {
			dockerfake.CancelledCreate(t, func(ctx context.Context, cli *client.Client) error {
				return run(ctx, docker.Wrap(cli)) //nolint:contextcheck // Wrap's monitor has no context
			})
		})
	}
}
