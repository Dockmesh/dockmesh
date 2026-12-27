package compose

import (
	"slices"
	"strings"

	composetypes "github.com/compose-spec/compose-go/v2/types"

	"github.com/dockmesh/dockmesh/internal/safepath"
)

// Mounts is what the containers of a stack mount from their host.
type Mounts struct {
	// Volumes are Docker volume names.
	Volumes []string
	// Paths are host paths: bind mounts, config and secret files, and the
	// directories behind volumes with driver options (safepath.VolumePaths).
	Paths []string
	// Containers are the containers whose mounts volumes_from takes over.
	Containers []string
}

// Empty reports whether nothing is mounted.
func (m Mounts) Empty() bool {
	return len(m.Volumes) == 0 && len(m.Paths) == 0 && len(m.Containers) == 0
}

// Add takes over the mounts of o.
func (m *Mounts) Add(o Mounts) {
	m.Volumes = append(m.Volumes, o.Volumes...)
	m.Paths = append(m.Paths, o.Paths...)
	m.Containers = append(m.Containers, o.Containers...)
	m.normalize()
}

func (m *Mounts) normalize() {
	for _, l := range []*[]string{&m.Volumes, &m.Paths, &m.Containers} {
		slices.Sort(*l)
		*l = slices.Compact(*l)
	}
}

// MountsOf collects what the services of proj and their pre_start hooks
// mount.
func MountsOf(proj *composetypes.Project) Mounts {
	var m Mounts
	for _, s := range mountSources(proj) {
		m.Paths = append(m.Paths, s.path)
	}
	for _, v := range proj.Volumes {
		m.Paths = append(m.Paths, safepath.VolumePaths(v.DriverOpts)...)
	}
	for _, svc := range proj.Services {
		volumes := slices.Clone(svc.Volumes)
		for _, p := range svc.PreStart {
			volumes = append(volumes, p.Volumes...)
		}
		for _, v := range volumes {
			if v.Type == composetypes.VolumeTypeVolume && v.Source != "" {
				m.Volumes = append(m.Volumes, volumeName(proj, v.Source))
			}
		}
		for _, from := range svc.VolumesFrom {
			if c, ok := strings.CutPrefix(from, "container:"); ok {
				c, _, _ = strings.Cut(c, ":")
				m.Containers = append(m.Containers, c)
			}
		}
	}
	m.normalize()
	return m
}

func volumeName(proj *composetypes.Project, key string) string {
	vol, ok := proj.Volumes[key]
	switch {
	case !ok:
		return key
	case vol.Name != "":
		return vol.Name
	}
	return proj.Name + "_" + key
}
