package compose

import (
	"context"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	composetypes "github.com/compose-spec/compose-go/v2/types"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"
)

const parkedInfix = "-dmold-"

// ParkedName is the name a container gets while its replacement starts.
func ParkedName(name string) string {
	return fmt.Sprintf("%s%s%d", name, parkedInfix, time.Now().Unix())
}

// IsParked reports whether c was set aside for a replacement. One that
// could not be removed still carries the service labels.
func IsParked(c container.Summary) bool {
	return slices.ContainsFunc(c.Names, func(n string) bool { return strings.Contains(n, parkedInfix) })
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

// anonymousVolume matches the name Docker gives a volume without one.
var anonymousVolume = regexp.MustCompile(`^[0-9a-f]{64}$`)

// keepAnonymousVolumes mounts the anonymous volumes of the container being
// replaced in the new one, where it still has an anonymous volume: a
// compose path without a source, or a VOLUME of its image. Named volumes
// are left out, so removing one from the compose file takes effect.
// Call it before the old container is removed.
func keepAnonymousVolumes(ctx context.Context, cli *client.Client, old []container.MountPoint, image string, hostCfg *container.HostConfig) error {
	old = slices.DeleteFunc(slices.Clone(old), func(m container.MountPoint) bool {
		return m.Type != mount.TypeVolume || !anonymousVolume.MatchString(m.Name)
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
			wanted[path.Clean(m.Target)] = true
		}
	}
	old = slices.DeleteFunc(old, func(m container.MountPoint) bool { return !wanted[path.Clean(m.Destination)] })
	CarryVolumes(old, &container.Config{}, hostCfg)
	return nil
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
