package host

import (
	"context"
	"testing"

	"github.com/moby/moby/client"

	"github.com/dockmesh/dockmesh/internal/docker"
	"github.com/dockmesh/dockmesh/internal/docker/dockertest"
)

func TestCancelledCreateLeavesNoHelper(t *testing.T) {
	for name, run := range map[string]func(context.Context, *client.Client) error{
		"volume tar": func(ctx context.Context, cli *client.Client) error {
			_, err := tarVolumeHelper(ctx, docker.Wrap(cli), "data") //nolint:contextcheck // Wrap's monitor has no context
			return err
		},
		"browse": func(ctx context.Context, cli *client.Client) error {
			_, err := dockerHelperRunner(cli, "data")(ctx, "ls", 1024)
			return err
		},
		"download": func(ctx context.Context, cli *client.Client) error {
			_, err := openFileViaHelper(ctx, cli, "data", "a.txt")
			return err
		},
	} {
		t.Run(name, func(t *testing.T) { dockertest.CancelledCreate(t, run) })
	}
}
