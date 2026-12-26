package host

import (
	"context"
	"path"
	"slices"
	"strings"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"

	"github.com/dockmesh/dockmesh/internal/compose"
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
	// dirs maps the host directory of a mounted volume to its name.
	dirs map[string]string
	// all are the host's containers, for volumes_from and for what a
	// stack mounts already.
	all []container.Summary
}

// Has reports whether the volume name is one of Dockmesh's own.
func (o OwnVolumes) Has(name string) bool { return namedOwnVolumes[name] || o.mounted[name] }

// Project reports whether the compose project runs one of Dockmesh's own
// containers.
func (o OwnVolumes) Project(name string) bool { return o.projects[name] }

// FindOwnVolumes collects the volumes that Dockmesh's own containers in cs
// mount, whatever they are named. Helpers don't count: they mount the
// user's volume they read or write.
func FindOwnVolumes(hostID string, cs []container.Summary) OwnVolumes {
	o := OwnVolumes{mounted: map[string]bool{}, projects: map[string]bool{}, dirs: map[string]string{}, all: cs}
	for _, c := range cs {
		if !IsOwnContainer(hostID, c) {
			continue
		}
		if strings.HasSuffix(c.Labels["dockmesh.component"], "-helper") && !isOwnImageOrSelf(hostID, c) {
			continue
		}
		if p := c.Labels["com.docker.compose.project"]; p != "" {
			o.projects[p] = true
		}
		for _, m := range c.Mounts {
			if m.Type == mount.TypeVolume && m.Name != "" {
				o.mounted[m.Name] = true
				if m.Source != "" {
					o.dirs[strings.TrimSuffix(path.Clean(m.Source), "/_data")] = m.Name
				}
			}
		}
	}
	return o
}

// In returns the names of Dockmesh's own volumes among m, sorted. A host
// path counts when it is the directory of such a volume or lies in it.
func (o OwnVolumes) In(m compose.Mounts) []string {
	var out []string
	for _, v := range m.Volumes {
		if o.Has(v) {
			out = append(out, v)
		}
	}
	for _, p := range m.Paths {
		if v := o.ofPath(p); v != "" {
			out = append(out, v)
		}
	}
	for _, ref := range m.Containers {
		out = append(out, o.OfContainer(ref)...)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func (o OwnVolumes) ofPath(p string) string {
	p = path.Clean(p)
	for dir, name := range o.dirs {
		if p == dir || strings.HasPrefix(p, dir+"/") {
			return name
		}
	}
	for name := range namedOwnVolumes {
		if strings.Contains(p+"/", "/volumes/"+name+"/") {
			return name
		}
	}
	return ""
}

// OfMounts is In for the mounts of a container.
func (o OwnVolumes) OfMounts(mounts []container.MountPoint) []string {
	var m compose.Mounts
	for _, mp := range mounts {
		if mp.Type == mount.TypeVolume {
			m.Volumes = append(m.Volumes, mp.Name)
		} else if mp.Source != "" {
			m.Paths = append(m.Paths, mp.Source)
		}
	}
	return o.In(m)
}

// OfContainer is OfMounts for the container with the name or ID ref.
func (o OwnVolumes) OfContainer(ref string) []string {
	var byPrefix []string
	for _, c := range o.all {
		if c.ID == ref || slices.Contains(c.Names, "/"+strings.TrimPrefix(ref, "/")) {
			return o.OfMounts(c.Mounts)
		}
		if ref != "" && strings.HasPrefix(c.ID, ref) {
			byPrefix = append(byPrefix, o.OfMounts(c.Mounts)...)
		}
	}
	return byPrefix
}

// OfProject is OfMounts for all containers of the compose project.
func (o OwnVolumes) OfProject(name string) []string {
	var out []string
	for _, c := range o.all {
		if strings.EqualFold(c.Labels[compose.LabelProject], name) {
			out = append(out, o.OfMounts(c.Mounts)...)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// OwnVolumesNotKept returns Dockmesh's own volumes that the stack would
// mount on h, and which of them none of its containers there mounts yet.
// Deploys and scales nobody watches use it.
func OwnVolumesNotKept(ctx context.Context, h Host, stack, composeYAML, envContent string) (own, added []string, err error) {
	proj, err := LoadComposeText(WithEngine(ctx, h), stack, composeYAML, envContent)
	if err != nil {
		return nil, nil, err
	}
	m := compose.MountsOf(proj)
	if m.Empty() {
		return nil, nil, nil
	}
	set, err := ListOwnVolumes(ctx, h)
	if err != nil {
		return nil, nil, err
	}
	own = set.In(m)
	kept := set.OfProject(stack)
	for _, v := range own {
		if !slices.Contains(kept, v) {
			added = append(added, v)
		}
	}
	return own, added, nil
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
