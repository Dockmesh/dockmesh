package updater

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	composetypes "github.com/compose-spec/compose-go/v2/types"
	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/moby/moby/api/types/container"
	dnetwork "github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
)

// newSpec is the container a swap creates in place of the old one.
type newSpec struct {
	cfg     *container.Config
	hostCfg *container.HostConfig
	netCfg  *dnetwork.NetworkingConfig
	// health drives compose.WaitHealthy; nil means "still running after
	// the grace period" is enough.
	health *composetypes.ServiceConfig
	// mask hides values in an error that can quote the healthcheck's output.
	mask func(error) error
}

// swapContainer replaces old with a container built from spec under the
// same name. The old container is renamed aside and stopped, not removed,
// until the new one runs (and passes its healthcheck); any failure before
// that removes the new container and puts the old one back.
func swapContainer(ctx context.Context, cli *client.Client, old *container.InspectResponse, spec newSpec) (string, error) {
	if old.HostConfig != nil && old.HostConfig.AutoRemove {
		return "", errors.New("container was started with --rm; stopping it would delete it, recreate it without auto-remove first")
	}
	name := strings.TrimPrefix(old.Name, "/")
	parked := compose.ParkedName(name)
	wasRunning := old.State != nil && (old.State.Running || old.State.Paused)

	compose.CarryVolumes(old.Mounts, spec.cfg, spec.hostCfg)

	if _, err := cli.ContainerRename(ctx, old.ID, client.ContainerRenameOptions{NewName: parked}); err != nil {
		return "", fmt.Errorf("rename old container: %w", err)
	}
	restore := func(cause error) error {
		// The caller's ctx may be what failed; putting the old container
		// back must still happen.
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		if _, err := cli.ContainerRename(rctx, old.ID, client.ContainerRenameOptions{NewName: name}); err != nil {
			return fmt.Errorf("%w; restoring the old container failed too, it is kept as %s: %w", cause, parked, err)
		}
		if wasRunning {
			if _, err := cli.ContainerStart(rctx, old.ID, client.ContainerStartOptions{}); err != nil {
				return fmt.Errorf("%w; old container restored but not restarted: %w", cause, err)
			}
		}
		return cause
	}
	discard := func(id string) {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if _, err := cli.ContainerRemove(rctx, id, client.ContainerRemoveOptions{Force: true}); err != nil {
			slog.Warn("updater: remove failed replacement", "container", id, "err", err)
		}
	}

	if wasRunning {
		if _, err := cli.ContainerStop(ctx, old.ID, client.ContainerStopOptions{}); err != nil {
			return "", restore(fmt.Errorf("stop old container: %w", err))
		}
	}
	resp, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{Config: spec.cfg, HostConfig: spec.hostCfg, NetworkingConfig: spec.netCfg, Name: name})
	if err != nil {
		return "", restore(fmt.Errorf("create: %w", err))
	}
	if _, err := cli.ContainerStart(ctx, resp.ID, client.ContainerStartOptions{}); err != nil {
		discard(resp.ID)
		return "", restore(fmt.Errorf("start: %w", err))
	}
	if err := compose.WaitHealthy(ctx, cli, resp.ID, spec.health); err != nil {
		discard(resp.ID)
		return "", restore(fmt.Errorf("new container did not come up: %w", spec.mask(err)))
	}
	if _, err := cli.ContainerRemove(ctx, old.ID, client.ContainerRemoveOptions{}); err != nil {
		slog.Warn("updater: old container left behind", "container", parked, "err", err)
	}
	return resp.ID, nil
}
