package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/volume"

	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/safepath"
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
	// aliases maps other volumes that lead into such a directory to the
	// name of the own volume there.
	aliases map[string]string
	// all are the host's containers, for volumes_from and for what a
	// stack mounts already.
	all []container.Summary
}

// Has reports whether the volume name is one of Dockmesh's own.
func (o OwnVolumes) Has(name string) bool {
	return namedOwnVolumes[name] || o.mounted[name] || o.aliases[name] != ""
}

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

// ErrContainerUnknown means a container that a stack takes mounts from isn't
// there, so its volumes can't be checked.
var ErrContainerUnknown = errors.New("can't check the volumes of a container that isn't on the host; create it first")

// Check is In that fails when a container of m isn't on the host.
func (o OwnVolumes) Check(m compose.Mounts) ([]string, error) {
	own := o.In(m)
	if len(own) > 0 {
		return own, nil
	}
	for _, ref := range m.Containers {
		if id, _ := o.Container(ref); id == "" {
			return nil, fmt.Errorf("%w: %s", ErrContainerUnknown, ref)
		}
	}
	return nil, nil
}

// In returns the names of Dockmesh's own volumes among m, sorted. A host
// path counts when it is the directory of such a volume or lies in it.
func (o OwnVolumes) In(m compose.Mounts) []string {
	var out []string
	for _, v := range m.Volumes {
		if own := o.aliases[v]; own != "" {
			out = append(out, own)
		} else if o.Has(v) {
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
	_, own := o.Container(ref)
	return own
}

// Container returns the ID of the container with the name or ID ref and
// Dockmesh's own volumes it mounts. The ID is "" when none matches or the
// start of an ID fits several. The order is Docker's, since a container can
// be named like the ID of another one.
func (o OwnVolumes) Container(ref string) (id string, own []string) {
	if ref == "" {
		return "", nil
	}
	name := "/" + strings.TrimPrefix(ref, "/")
	for _, match := range []func(container.Summary) bool{
		func(c container.Summary) bool { return c.ID == ref },
		func(c container.Summary) bool { return slices.Contains(c.Names, name) },
		func(c container.Summary) bool { return strings.HasPrefix(c.ID, ref) },
	} {
		i := slices.IndexFunc(o.all, match)
		if i < 0 {
			continue
		}
		if slices.ContainsFunc(o.all[i+1:], match) {
			return "", nil
		}
		return o.all[i].ID, o.OfMounts(o.all[i].Mounts)
	}
	return "", nil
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
	if own, err = set.Check(m); err != nil {
		return nil, nil, err
	}
	kept := set.OfProject(stack)
	for _, v := range own {
		if !slices.Contains(kept, v) {
			added = append(added, v)
		}
	}
	return own, added, nil
}

// ListOwnVolumes is FindOwnVolumes for the containers of h, stopped ones
// included, and for its volumes whose driver options lead into one.
func ListOwnVolumes(ctx context.Context, h Host) (OwnVolumes, error) {
	cs, err := h.ListContainers(ctx, true)
	if err != nil {
		return OwnVolumes{}, err
	}
	vols, err := h.ListVolumes(ctx)
	if err != nil {
		return OwnVolumes{}, err
	}
	o := FindOwnVolumes(h.ID(), cs)
	// An agent's volumes arrive as decoded JSON.
	raw, err := json.Marshal(vols)
	if err != nil {
		return OwnVolumes{}, err
	}
	var list []volume.Volume
	if err := json.Unmarshal(raw, &list); err != nil {
		return OwnVolumes{}, fmt.Errorf("read the volumes: %w", err)
	}
	o.addAliases(list)
	return o, nil
}

// addAliases runs until nothing is new: an alias can lead into another one.
func (o *OwnVolumes) addAliases(vols []volume.Volume) {
	o.aliases = map[string]string{}
	for _, v := range vols {
		if o.Has(v.Name) {
			for _, p := range safepath.VolumePaths(v.Options) {
				o.dirs[p] = v.Name
			}
		}
	}
	for found := true; found; {
		found = false
		for _, v := range vols {
			if o.Has(v.Name) {
				continue
			}
			for _, p := range safepath.VolumePaths(v.Options) {
				if own := o.ofPath(p); own != "" {
					o.aliases[v.Name] = own
					if v.Mountpoint != "" {
						o.dirs[strings.TrimSuffix(path.Clean(v.Mountpoint), "/_data")] = own
					}
					found = true
					break
				}
			}
		}
	}
}
