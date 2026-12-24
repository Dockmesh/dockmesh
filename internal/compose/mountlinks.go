package compose

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"

	composetypes "github.com/compose-spec/compose-go/v2/types"

	"github.com/dockmesh/dockmesh/internal/linkguard"
	"github.com/dockmesh/dockmesh/internal/safepath"
)

// checkMountLinks refuses a deploy whose binds, configs or secrets name a
// path in the stack folder that a link leads into Dockmesh's own folders,
// to a file another stack deploys from, or to a folder around either. A
// path written out in the compose file is the author's choice and passes.
//
// Docker resolves these paths by itself, now and at every later start of a
// container, so unlike the files Dockmesh reads they are only checked here.
func checkMountLinks(proj *composetypes.Project) error {
	dir := proj.WorkingDir
	if !filepath.IsAbs(dir) {
		return nil
	}
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil //nolint:nilerr // the folder doesn't exist yet, so nothing in it is a link
	}
	check := func(what, src string) error {
		if !filepath.IsAbs(src) || !within(dir, filepath.Clean(src)) {
			return nil
		}
		real, err := filepath.EvalSymlinks(src)
		if err != nil || within(realDir, real) {
			return nil //nolint:nilerr // Docker reports or creates a missing source
		}
		place := linkguard.Locate(real, filepath.Dir(dir))
		other := place.Stack != "" && place.Stack != filepath.Base(dir)
		if place.Own || linkguard.Contains(real) || other && (place.Rel == "." || isDeployedFile(place.Rel)) {
			return refused("%s: %s is a link to %s, which holds files of Dockmesh or of another stack; replace the link, or write the path into the compose file if you want it",
				what, filepath.Base(src), safepath.Printable(real))
		}
		return nil
	}
	for _, name := range slices.Sorted(maps.Keys(proj.Services)) {
		svc := proj.Services[name]
		volumes := slices.Clone(svc.Volumes)
		for _, p := range svc.PreStart {
			volumes = append(volumes, p.Volumes...)
		}
		for _, v := range volumes {
			if v.Type != composetypes.VolumeTypeBind {
				continue
			}
			if err := check(fmt.Sprintf("service %s: bind", name), v.Source); err != nil {
				return err
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(proj.Configs)) {
		if err := check("config "+name, proj.Configs[name].File); err != nil {
			return err
		}
	}
	for _, name := range slices.Sorted(maps.Keys(proj.Secrets)) {
		if err := check("secret "+name, proj.Secrets[name].File); err != nil {
			return err
		}
	}
	return nil
}
