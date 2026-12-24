package host

import (
	"context"
	"strings"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"

	"github.com/dockmesh/dockmesh/internal/docker"
)

// OwnImagePrefix is the registry path of the server and agent images.
const OwnImagePrefix = "ghcr.io/dockmesh/"

// namedOwnVolumes hold the proxy's config and ACME/TLS private keys and
// an agent's client certificate. They count even when no container mounts
// them, such as while the proxy is off.
var namedOwnVolumes = map[string]bool{
	"dockmesh-caddy-data":   true,
	"dockmesh-caddy-config": true,
	"dockmesh-agent":        true,
}

// IsOwnContainer reports whether a container list entry of hostID is one
// of Dockmesh's own containers.
func IsOwnContainer(hostID string, c container.Summary) bool {
	return isOwnImageOrSelf(hostID, c) || c.Labels["dockmesh.component"] != ""
}

func isOwnImageOrSelf(hostID string, c container.Summary) bool {
	if hostID == "local" || hostID == "" {
		if self := SelfContainerID(); self != "" && c.ID == self {
			return true
		}
	}
	return strings.HasPrefix(c.Image, OwnImagePrefix)
}

// OwnVolumes are the volumes of one host that hold Dockmesh's own data and
// the compose projects that run its containers.
type OwnVolumes struct {
	mounted  map[string]bool
	projects map[string]bool
}

// Has reports whether the volume name is one of Dockmesh's own.
func (o OwnVolumes) Has(name string) bool { return namedOwnVolumes[name] || o.mounted[name] }

// Project reports whether the compose project runs one of Dockmesh's own
// containers.
func (o OwnVolumes) Project(name string) bool { return o.projects[name] }

// FindOwnVolumes collects the volumes that Dockmesh's own containers in cs
// mount, whatever they are named. Backup helpers don't count: they mount
// the user's volume they read or write.
func FindOwnVolumes(hostID string, cs []container.Summary) OwnVolumes {
	o := OwnVolumes{mounted: map[string]bool{}, projects: map[string]bool{}}
	for _, c := range cs {
		if !IsOwnContainer(hostID, c) {
			continue
		}
		if c.Labels["dockmesh.component"] == docker.BackupHelperComponent && !isOwnImageOrSelf(hostID, c) {
			continue
		}
		if p := c.Labels["com.docker.compose.project"]; p != "" {
			o.projects[p] = true
		}
		for _, m := range c.Mounts {
			if m.Type == mount.TypeVolume && m.Name != "" {
				o.mounted[m.Name] = true
			}
		}
	}
	return o
}

// ListOwnVolumes is FindOwnVolumes for the containers of h, stopped ones
// included.
func ListOwnVolumes(ctx context.Context, h Host) (OwnVolumes, error) {
	cs, err := h.ListContainers(ctx, true)
	if err != nil {
		return OwnVolumes{}, err
	}
	return FindOwnVolumes(h.ID(), cs), nil
}
