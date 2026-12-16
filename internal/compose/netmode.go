package compose

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	composetypes "github.com/compose-spec/compose-go/v2/types"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

// networkOwner returns the service whose network svc shares
// (`network_mode: service:<name>`).
func networkOwner(svc composetypes.ServiceConfig) (string, bool) {
	return strings.CutPrefix(svc.NetworkMode, composetypes.ServicePrefix)
}

// checkNetworkMode refuses settings Docker can't apply to a container
// that uses another container's network.
func checkNetworkMode(svc composetypes.ServiceConfig) error {
	mode := svc.NetworkMode
	_, isService := networkOwner(svc)
	ref, isContainer := strings.CutPrefix(mode, composetypes.ContainerPrefix)
	switch {
	case isContainer && ref == "":
		return errors.New("network_mode: container: needs a container name")
	case !isService && !isContainer:
		return nil
	case len(svc.Ports) > 0:
		return fmt.Errorf("ports can't be combined with network_mode: %s; publish them on the container that owns the network", mode)
	case len(svc.Networks) > 0:
		return fmt.Errorf("networks can't be combined with network_mode: %s; attach the container that owns the network", mode)
	case svc.Hostname != "":
		return fmt.Errorf("hostname can't be combined with network_mode: %s; the container gets the name of the network's owner", mode)
	}
	return nil
}

// joinNetworkOwner replaces `service:<name>` with the container of that
// service, the form Docker knows.
func joinNetworkOwner(ctx context.Context, cli *client.Client, stack string, svc composetypes.ServiceConfig) (composetypes.ServiceConfig, error) {
	owner, ok := networkOwner(svc)
	if !ok {
		return svc, nil
	}
	id, err := runningContainer(ctx, cli, stack, owner)
	if err != nil {
		return svc, err
	}
	svc.NetworkMode = composetypes.ContainerPrefix + id
	return svc, nil
}

// runningContainer returns the first running replica of a service.
func runningContainer(ctx context.Context, cli *client.Client, stack, service string) (string, error) {
	cs, err := ServiceContainers(ctx, cli, stack, service)
	if err != nil {
		return "", err
	}
	for _, c := range cs {
		if c.State == container.StateRunning {
			return c.ID, nil
		}
	}
	return "", fmt.Errorf("network_mode: service:%s: %s has no running container", service, service)
}

// Dependents are the running containers that don't survive the
// replacement of another service's containers: those that share its
// network, and those with `restart: true` on it.
type Dependents struct {
	proj    *composetypes.Project
	service string
	order   []string
	running map[string][]container.Summary
}

// FindDependents collects them before service is replaced. Afterwards a
// container that lost its network may have stopped by itself and would
// look like one the user stopped.
func FindDependents(ctx context.Context, cli *client.Client, proj *composetypes.Project, service string) (*Dependents, error) {
	order, err := deployOrder(proj)
	if err != nil {
		return nil, err
	}
	d := &Dependents{proj: proj, service: service, running: map[string][]container.Summary{}}
	affected := map[string]bool{service: true}
	for _, name := range order {
		for dep, cfg := range dependencies(proj, proj.Services[name]) {
			if affected[dep] && cfg.Restart {
				affected[name] = true
			}
		}
		if !affected[name] || name == service {
			continue
		}
		cs, err := ServiceContainers(ctx, cli, proj.Name, name)
		if err != nil {
			return nil, err
		}
		cs = slices.DeleteFunc(cs, func(c container.Summary) bool { return !isUp(c) || IsParked(c) })
		if len(cs) > 0 {
			d.order = append(d.order, name)
			d.running[name] = cs
		}
	}
	return d, nil
}

// ShareNetwork returns the services with running containers in the
// network of the service itself.
func (d *Dependents) ShareNetwork() []string {
	var out []string
	for _, name := range d.order {
		if owner, ok := networkOwner(d.proj.Services[name]); ok && owner == d.service {
			out = append(out, name)
		}
	}
	return out
}

// renewWait bounds Renew, which goes on when the caller's context ends:
// without it the containers would stay cut off from their network.
const renewWait = 10 * time.Minute

// Renew recreates the containers that share a replaced container's
// network and restarts the others. It tries every service and returns
// what failed.
func (d *Dependents) Renew(ctx context.Context, cli *client.Client) error {
	return d.renew(ctx, cli, map[string]bool{d.service: true})
}

// RenewDetached renews only what hangs on a container that is gone, for
// a scale, which leaves most containers of the service in place.
func (d *Dependents) RenewDetached(ctx context.Context, cli *client.Client) error {
	return d.renew(ctx, cli, map[string]bool{})
}

func (d *Dependents) renew(ctx context.Context, cli *client.Client, replaced map[string]bool) error {
	if len(d.order) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), renewWait)
	defer cancel()
	var errs []error
	for _, name := range d.order {
		svc := d.proj.Services[name]
		renew := false
		for dep, cfg := range dependencies(d.proj, svc) {
			renew = renew || (cfg.Restart && replaced[dep])
		}
		owner, shares := networkOwner(svc)
		for _, c := range d.running[name] {
			var err error
			switch {
			case shares:
				var ownerID string
				if ownerID, err = runningContainer(ctx, cli, d.proj.Name, owner); err != nil {
					break
				}
				attached := c.HostConfig.NetworkMode == composetypes.ContainerPrefix+ownerID
				if !renew && attached {
					continue
				}
				err = recreateInNetwork(ctx, cli, d.proj, svc, c.ID, ownerID)
			case renew:
				if _, err = cli.ContainerRestart(ctx, c.ID, client.ContainerRestartOptions{}); err == nil {
					err = waitReady(ctx, cli, d.proj, svc, c.ID)
				}
			default:
				continue
			}
			replaced[name] = true
			if err != nil {
				errs = append(errs, fmt.Errorf("service %s depends on %s and could not be restarted: %w", name, d.service, err))
			}
		}
	}
	return errors.Join(errs...)
}

// recreateInNetwork replaces a container with one of the same
// configuration in ownerID's network. The configuration comes from the
// container and not from the compose file, which may hold changes that
// were never deployed, and the image is the one it runs, even when its
// tag has moved since.
func recreateInNetwork(ctx context.Context, cli *client.Client, proj *composetypes.Project, svc composetypes.ServiceConfig, id, ownerID string) error {
	res, err := cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		return fmt.Errorf("inspect: %w", err)
	}
	old := res.Container
	if old.Config == nil || old.HostConfig == nil {
		return errors.New("inspect returned no configuration")
	}
	cfg, hostCfg := *old.Config, *old.HostConfig
	// Docker fills these in from the network's owner and the image and
	// refuses them on create.
	cfg.Hostname, cfg.Domainname, cfg.ExposedPorts = "", "", nil
	// The old container's swap mark doesn't apply to this one.
	cfg.Labels = maps.Clone(cfg.Labels)
	delete(cfg.Labels, LabelSwap)
	hostCfg.NetworkMode = container.NetworkMode(composetypes.ContainerPrefix + ownerID)
	hostCfg.Mounts = slices.Clone(hostCfg.Mounts)
	CarryVolumes(old.Mounts, &cfg, &hostCfg)

	if img, err := cli.ImageInspect(ctx, cfg.Image); old.Image != "" && (err != nil || img.ID != old.Image) {
		cfg.Image = old.Image
	}

	// Renaming fails when the container was removed meanwhile, so a stack
	// stopped at the same time doesn't get it back.
	name := strings.TrimPrefix(old.Name, "/")
	if _, err := cli.ContainerRename(ctx, id, client.ContainerRenameOptions{NewName: ParkedName(name)}); err != nil {
		return fmt.Errorf("rename: %w", err)
	}
	// The time Renew has left may be what failed the recreate.
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), renewWait+2*time.Minute)
	defer cancel()
	restore := func(cause error) error {
		if _, err := cli.ContainerRename(cleanupCtx, id, client.ContainerRenameOptions{NewName: name}); err != nil {
			return fmt.Errorf("%w; restoring the old container failed: %w", cause, err)
		}
		if _, err := cli.ContainerStart(cleanupCtx, id, client.ContainerStartOptions{}); err != nil {
			return fmt.Errorf("%w; the old container is kept but doesn't start: %w", cause, err)
		}
		return cause
	}
	if _, err := cli.ContainerStop(ctx, id, client.ContainerStopOptions{}); err != nil {
		return restore(fmt.Errorf("stop: %w", err))
	}
	resp, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{Config: &cfg, HostConfig: &hostCfg, Name: name})
	if err != nil {
		return restore(fmt.Errorf("create: %w", err))
	}
	if _, err := cli.ContainerStart(ctx, resp.ID, client.ContainerStartOptions{}); err != nil {
		if rerr := removeContainer(cleanupCtx, cli, resp.ID); rerr != nil {
			return fmt.Errorf("start: %w; removing the new container failed: %w", err, rerr)
		}
		return restore(fmt.Errorf("start: %w", err))
	}
	_, err = cli.ContainerRemove(cleanupCtx, id, client.ContainerRemoveOptions{Force: true})
	if cerrdefs.IsNotFound(err) || cerrdefs.IsConflict(err) {
		// Someone else removed it, most likely a stop of the stack, which
		// doesn't know the new container.
		err = errors.Join(errors.New("the container was removed meanwhile"), removeContainer(cleanupCtx, cli, resp.ID))
	}
	if err != nil {
		return fmt.Errorf("remove old: %w", err)
	}
	return waitReady(ctx, cli, proj, svc, resp.ID)
}
