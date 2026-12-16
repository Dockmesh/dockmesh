package compose

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"time"

	composetypes "github.com/compose-spec/compose-go/v2/types"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/dockmesh/dockmesh/internal/docker"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"
)

const parkedInfix = "-dmold-"

// ParkedName is the name a container has during a swap while another one
// holds name.
func ParkedName(name string) string {
	return fmt.Sprintf("%s%s%d", name, parkedInfix, time.Now().Unix())
}

// IsParked reports whether c has a parked name: the old or the new
// container of a swap. One left behind still carries the service labels.
func IsParked(c container.Summary) bool {
	_, ok := parkedFor(c)
	return ok
}

// parkedFor returns the name a container with a parked name is meant for.
func parkedFor(c container.Summary) (string, bool) {
	for _, n := range c.Names {
		if name, _, ok := strings.Cut(n, parkedInfix); ok {
			return name, true
		}
		if name, _, ok := libraryReplacement(n, c.Labels); ok {
			return "/" + name, true
		}
	}
	return "", false
}

// CarryVolumes makes the new container reuse the old one's volumes at
// every mount point the new config doesn't already bind by name.
// Without it, anonymous volumes (`-v /data`, image VOLUME, compose
// `- /data`) are replaced by fresh empty ones on every recreate.
func CarryVolumes(old []container.MountPoint, cfg *container.Config, hostCfg *container.HostConfig) {
	bound := make(map[string]bool)
	for _, b := range hostCfg.Binds {
		if dst := bindTarget(b); dst != "" {
			bound[dst] = true
		}
	}
	anon := make(map[string]int)
	for i, m := range hostCfg.Mounts {
		if m.Type == mount.TypeVolume && m.Source == "" {
			anon[m.Target] = i
			continue
		}
		bound[m.Target] = true
	}
	for _, m := range old {
		if m.Type != mount.TypeVolume || m.Name == "" || bound[m.Destination] {
			continue
		}
		if i, ok := anon[m.Destination]; ok {
			hostCfg.Mounts[i].Source = m.Name
			continue
		}
		hostCfg.Mounts = append(hostCfg.Mounts, mount.Mount{
			Type:     mount.TypeVolume,
			Source:   m.Name,
			Target:   m.Destination,
			ReadOnly: !m.RW,
		})
		delete(cfg.Volumes, m.Destination)
		bound[m.Destination] = true
	}
}

// keepAnonymousVolumes mounts the anonymous volumes of the container being
// replaced in the new one, where it still has an anonymous volume: a
// compose path without a source, or a VOLUME of its image. Named volumes
// are left out, so removing one from the compose file takes effect.
// Call it before removing the old container, so an error leaves that one
// running.
func keepAnonymousVolumes(ctx context.Context, cli *client.Client, old []container.MountPoint, image string, hostCfg *container.HostConfig) error {
	old = slices.DeleteFunc(slices.Clone(old), func(m container.MountPoint) bool {
		return m.Type != mount.TypeVolume || !docker.IsAnonymousVolume(m.Name)
	})
	if len(old) == 0 {
		return nil
	}
	img, err := cli.ImageInspect(ctx, image)
	if err != nil {
		return fmt.Errorf("image inspect %s: %w", image, err)
	}
	wanted := map[string]bool{}
	if img.Config != nil {
		for target := range img.Config.Volumes {
			wanted[path.Clean(target)] = true
		}
	}
	for _, m := range hostCfg.Mounts {
		if m.Type == mount.TypeVolume && m.Source == "" {
			wanted[m.Target] = true
		}
	}
	old = slices.DeleteFunc(old, func(m container.MountPoint) bool { return !wanted[path.Clean(m.Destination)] })
	CarryVolumes(old, &container.Config{}, hostCfg)
	return nil
}

// swapWait limits a swap, which goes on when the request is cancelled.
const swapWait = 2 * time.Minute

// createInPlace creates the container o describes, without starting it, in
// place of the old ones. It is created under a parked name first, so a
// config Docker refuses leaves the old ones running. The new one exists
// before the first old one is removed, so their anonymous volumes always
// belong to a container. LabelSwap lets ResolveInterrupted pick up a swap
// that a crash cut short.
func createInPlace(ctx context.Context, cli *client.Client, o client.ContainerCreateOptions, old []string) (string, error) {
	name := o.Name
	var mark swapMark
	if len(old) > 0 {
		mu := swapLock(name)
		mu.Lock()
		defer mu.Unlock()
		holder, err := cli.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
		if err == nil && !slices.Contains(old, holder.Container.ID) {
			return "", fmt.Errorf("the container name %s is already in use", name)
		}
		o.Name = ParkedName(name)
		mark.parked = o.Name
		for _, id := range old {
			before, err := inspectIfThere(ctx, cli, id)
			if err != nil {
				return "", err
			}
			up := before != nil && before.State != nil && before.State.Running
			mark.old = append(mark.old, swapOld{id: id, up: up})
		}
		o.Config = withSwapMark(o.Config, mark)
	}
	resp, err := cli.ContainerCreate(ctx, o)
	if err != nil {
		return "", fmt.Errorf("container create %s: %w", name, err)
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), swapWait)
	defer cancel()
	for i, id := range old {
		err := removeContainer(ctx, cli, id)
		if err == nil {
			continue
		}
		if _, gone := cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{}); cerrdefs.IsNotFound(gone) {
			continue
		}
		err = fmt.Errorf("remove existing %s: %w", name, err)
		if i > 0 {
			return "", fmt.Errorf("%w; its replacement is kept as %s", err, o.Name)
		}
		if mark.old[i].up {
			_, serr := cli.ContainerStart(ctx, id, client.ContainerStartOptions{})
			err = errors.Join(err, serr)
		}
		return "", errors.Join(err, removeContainer(ctx, cli, resp.ID))
	}
	if len(old) > 0 {
		if _, err := cli.ContainerRename(ctx, resp.ID, client.ContainerRenameOptions{NewName: name}); err != nil {
			return "", fmt.Errorf("rename %s to %s: %w", o.Name, name, err)
		}
	}
	return resp.ID, nil
}

// replicasOf drops containers a swap left under a parked name: they share
// their volumes with the one that holds the name. If none does, the newest
// parked one counts under that name.
func replicasOf(cs []container.Summary) []container.Summary {
	taken := map[string]bool{}
	var out, parked []container.Summary
	for _, c := range cs {
		if IsParked(c) {
			parked = append(parked, c)
			continue
		}
		out = append(out, c)
		for _, n := range c.Names {
			taken[n] = true
		}
	}
	slices.SortFunc(parked, func(a, b container.Summary) int { return cmp.Compare(b.Created, a.Created) })
	for _, c := range parked {
		name, _ := parkedFor(c)
		if !taken[name] {
			taken[name] = true
			c.Names = []string{name}
			out = append(out, c)
		}
	}
	return out
}

// bindTarget returns the container path of a `src:dst[:opts]` bind.
func bindTarget(b string) string {
	parts := strings.Split(b, ":")
	if len(parts) < 2 {
		return ""
	}
	// Windows sources carry a drive letter (`C:\x:/dst`).
	if len(parts) >= 3 && len(parts[0]) == 1 && strings.HasPrefix(parts[1], `\`) {
		return parts[2]
	}
	return parts[1]
}

// HealthFromConfig lets WaitHealthy honour a healthcheck that lives on
// the container (or its image) rather than in a compose file.
func HealthFromConfig(hc *container.HealthConfig) *composetypes.ServiceConfig {
	if hc == nil || len(hc.Test) == 0 || hc.Test[0] == "NONE" {
		return nil
	}
	out := &composetypes.HealthCheckConfig{Test: hc.Test}
	if hc.Interval > 0 {
		d := composetypes.Duration(hc.Interval)
		out.Interval = &d
	}
	if hc.StartPeriod > 0 {
		d := composetypes.Duration(hc.StartPeriod)
		out.StartPeriod = &d
	}
	if hc.Retries > 0 {
		r := uint64(hc.Retries)
		out.Retries = &r
	}
	return &composetypes.ServiceConfig{HealthCheck: out}
}
