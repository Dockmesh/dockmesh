package compose

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	composetypes "github.com/compose-spec/compose-go/v2/types"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/dockmesh/dockmesh/internal/docker"
	"github.com/dockmesh/dockmesh/internal/linkguard"
	"github.com/dockmesh/dockmesh/internal/safepath"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

// MountLinkRecords keeps which links in a stack folder a deploy on this
// host mounted, by their path in the folder, and where they led.
type MountLinkRecords interface {
	// Load returns ok false for a stack without a record.
	Load(stack string) (links map[string]string, ok bool, err error)
	Save(stack string, links map[string]string) error
}

var mountLinkRecords MountLinkRecords

// SetMountLinkRecords makes deploys refuse links that are new or lead
// elsewhere than at the last one. Agents use it: they can't ask anybody,
// and the server asks before it deploys on its own host.
func SetMountLinkRecords(r MountLinkRecords) { mountLinkRecords = r }

// enginePaths give whoever mounts them the whole host.
var enginePaths = []string{"/run/docker.sock", "/var/run/docker.sock", "/run/containerd", "/run/podman", "/var/lib/docker", "/var/lib/containers"}

// checkMountLinks refuses a project that mounts a path of the stack folder
// which a link leads into Dockmesh's own folders, into another stack's
// folder, to the container engine, or to a folder around one of them. A
// path written out in the compose file is the author's choice and passes.
//
// Docker resolves these paths by itself, now and at every later start of a
// container, so unlike the files Dockmesh reads they are only checked here.
func checkMountLinks(ctx context.Context, cli *client.Client, proj *composetypes.Project) error {
	_, _, err := judgeMountLinks(proj, hiddenLinks(ctx, cli, proj))
	return err
}

// CheckSwarmMountLinks is checkMountLinks for a stack deployed to a Swarm,
// whose binds name absolute paths. It sees the links in stackDir on this
// host, not those on other nodes. cli may be nil.
func CheckSwarmMountLinks(ctx context.Context, cli *client.Client, proj *composetypes.Project, stackDir string) error {
	p := *proj
	p.WorkingDir = stackDir
	hidden := hiddenLinks(ctx, cli, &p)
	if cli == nil {
		hidden = func(string, string) (bool, error) { return false, errors.New("no connection to Docker") }
	}
	_, _, err := judgeMountLinks(&p, hidden)
	return err
}

// mountLinks is checkMountLinks for a deploy: it records the links and
// returns those it is the first to use without anybody having been asked.
func mountLinks(ctx context.Context, cli *client.Client, proj *composetypes.Project) ([]string, error) {
	first, record, err := judgeMountLinks(proj, hiddenLinks(ctx, cli, proj))
	if err != nil {
		return nil, err
	}
	return first, record()
}

func hiddenLinks(ctx context.Context, cli *client.Client, proj *composetypes.Project) func(dir, rel string) (bool, error) {
	return func(dir, rel string) (bool, error) { return linkBelow(ctx, cli, proj, dir, rel) }
}

// judgeMountLinks returns the links proj is the first to use and a function
// that records its links, or why proj is refused. hidden reports whether rel, a path in
// a part of the stack folder this process can't read, goes through a link.
func judgeMountLinks(proj *composetypes.Project, hidden func(dir, rel string) (bool, error)) (first []string, record func() error, err error) {
	dir := proj.WorkingDir
	if !filepath.IsAbs(dir) {
		return nil, noRecord, nil
	}
	realDir, err := filepath.EvalSymlinks(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, noRecord, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("check the mounts of the stack: %w", err)
	}
	stack := filepath.Base(dir)
	links := map[string]string{}
	for _, m := range mountSources(proj) {
		src := filepath.Clean(m.path)
		if !filepath.IsAbs(src) || !within(dir, src) {
			continue
		}
		rel, err := filepath.Rel(dir, src)
		if err != nil {
			return nil, nil, err
		}
		real, unread, err := followLinks(realDir, rel)
		if err != nil {
			return nil, nil, refused("%s: %s: %v", m.what, safepath.Printable(rel), err)
		}
		if within(realDir, real) {
			if unread != "" {
				through, err := hidden(realDir, unread)
				if err != nil {
					return nil, nil, fmt.Errorf("%s: check %s for links: %w", m.what, safepath.Printable(rel), err)
				}
				if through {
					return nil, nil, refused("%s: %s leads through a link in a folder Dockmesh can't read; replace the link", m.what, safepath.Printable(rel))
				}
			}
			continue
		}
		if foreign(dir, real) {
			return nil, nil, refused("%s: %s is a link to %s, which belongs to Dockmesh, to another stack or to the container engine; replace the link, or write the path into the compose file if you want it",
				m.what, safepath.Printable(rel), safepath.Printable(real))
		}
		links[rel] = real
	}
	return compareRecorded(stack, links)
}

// foreign reports whether real, where a link in the stack folder dir leads,
// belongs to Dockmesh, another stack or the container engine.
func foreign(dir, real string) bool {
	place := linkguard.Locate(real, filepath.Dir(dir))
	return place.Own || linkguard.Contains(real) || isEnginePath(real) || place.Stack != "" && place.Stack != filepath.Base(dir)
}

func noRecord() error { return nil }

func compareRecorded(stack string, links map[string]string) (first []string, record func() error, err error) {
	if mountLinkRecords == nil {
		return nil, noRecord, nil
	}
	recorded, ok, err := mountLinkRecords.Load(stack)
	if err != nil {
		return nil, nil, fmt.Errorf("read the links stack %s mounted before: %w", stack, err)
	}
	for _, rel := range slices.Sorted(maps.Keys(links)) {
		if ok && recorded[rel] != links[rel] {
			return nil, nil, refused("%s is a link to %s that was not there at the last deploy on this host; replace the link, or write the path into the compose file if you want it",
				safepath.Printable(rel), safepath.Printable(links[rel]))
		}
		if !ok {
			first = append(first, fmt.Sprintf("%s is a link to %s and is mounted from there", safepath.Printable(rel), safepath.Printable(links[rel])))
		}
	}
	// Links of a service or override this deploy leaves out stay known.
	all := maps.Clone(links)
	maps.Copy(all, recorded)
	if ok && maps.Equal(all, recorded) {
		return nil, noRecord, nil
	}
	return first, func() error { return mountLinkRecords.Save(stack, all) }, nil
}

type mountSource struct{ what, path string }

// mountSources lists the host paths the project's containers mount.
func mountSources(proj *composetypes.Project) []mountSource {
	var out []mountSource
	for _, name := range slices.Sorted(maps.Keys(proj.Services)) {
		svc := proj.Services[name]
		volumes := slices.Clone(svc.Volumes)
		for _, p := range svc.PreStart {
			volumes = append(volumes, p.Volumes...)
		}
		for _, v := range volumes {
			if v.Type == composetypes.VolumeTypeBind {
				out = append(out, mountSource{"service " + name + ": bind", v.Source})
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(proj.Volumes)) {
		if o := proj.Volumes[name].DriverOpts; strings.Contains(o["o"], "bind") || o["type"] == "none" || o["type"] == "bind" {
			out = append(out, mountSource{"volume " + name, o["device"]})
		}
	}
	for _, name := range slices.Sorted(maps.Keys(proj.Configs)) {
		if f := proj.Configs[name].File; f != "" {
			out = append(out, mountSource{"config " + name, f})
		}
	}
	for _, name := range slices.Sorted(maps.Keys(proj.Secrets)) {
		if f := proj.Secrets[name].File; f != "" {
			out = append(out, mountSource{"secret " + name, f})
		}
	}
	return out
}

// StackMountLinks lists the paths of the stack folder that the containers
// of base, the content of compose.yaml, and the override mount through a
// link out of it. Files of services aren't looked at: a deploy can go on
// without an optional one.
func StackMountLinks(ctx context.Context, stackDir, stackName, envContent, overrideName string, base []byte) ([]stacks.Link, error) {
	if _, err := composeFilesWithOverride(stackDir, overrideName); err != nil {
		return nil, err
	}
	live, err := openStackFiles(stackDir)
	if err != nil {
		return nil, err
	}
	defer live.Close()
	staged, cleanup, err := NewStagingDir("", "dockmesh-links-"+stackName+"-")
	if err != nil {
		return nil, err
	}
	defer cleanup()
	files, err := openStackFiles(staged)
	if err != nil {
		return nil, err
	}
	defer files.Close()
	files.from, files.fetched = live, map[string][]byte{}
	if err := files.root.WriteFile("compose.yaml", base, 0o600); err != nil {
		return nil, err
	}
	if overrideName != "" {
		name := "compose." + overrideName + ".yaml"
		overlay, err := live.read(filepath.Join(live.dir, name))
		if err != nil {
			return nil, err
		}
		if err := files.root.WriteFile(name, overlay, 0o600); err != nil {
			return nil, err
		}
	}
	proj, err := loadUnresolved(ctx, files, composeFiles(files.dir, overrideName), stackName, envContent, false)
	if err != nil {
		return nil, err
	}
	return mountLinksOf(stackDir, proj), nil
}

// mountLinksOf lists the links proj mounts from the stack folder. Those a
// deploy refuses are left out; the deploy says what is wrong.
func mountLinksOf(stackDir string, proj *composetypes.Project) []stacks.Link {
	realDir, err := filepath.EvalSymlinks(stackDir)
	if err != nil {
		return nil
	}
	var out []stacks.Link
	for _, m := range mountSources(proj) {
		src := m.path
		if !filepath.IsAbs(src) {
			src = filepath.Join(stackDir, src)
		}
		src = filepath.Clean(src)
		rel, err := filepath.Rel(stackDir, src)
		if err != nil || !within(stackDir, src) {
			continue
		}
		if real, _, err := followLinks(realDir, rel); err == nil && !within(realDir, real) && !foreign(stackDir, real) {
			out = append(out, stacks.MountLink(filepath.ToSlash(rel), real))
		}
	}
	return out
}

func isEnginePath(real string) bool {
	rootless, _ := filepath.Glob("/run/user/*/docker.sock")
	for _, p := range append(rootless, enginePaths...) {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			p = r
		}
		if within(real, p) || within(p, real) {
			return true
		}
	}
	return false
}

// followLinks resolves rel below dir as far as this process can. Docker
// resolves the same path as root, so a part that can't be read is no
// reason to take the path as it is written: unread is the rest from there,
// relative to dir. It is an error when the rest can't be asked about: it
// climbs, or lies outside dir. A missing part has no links behind it.
func followLinks(dir, rel string) (real, unread string, err error) {
	real = dir
	rest := strings.Split(filepath.Clean(rel), string(filepath.Separator))
	for hops := 0; len(rest) > 0; {
		part := rest[0]
		rest = rest[1:]
		switch part {
		case "", ".":
			continue
		case "..":
			real = filepath.Dir(real)
			continue
		}
		next := filepath.Join(real, part)
		fi, err := os.Lstat(next)
		if err != nil {
			missing := errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
			if !missing && (!within(dir, next) || slices.Contains(rest, "..")) {
				return "", "", fmt.Errorf("a link leads to %s, where Dockmesh can't check it; replace the link, or write the path into the compose file if you want it", safepath.Printable(next))
			}
			real = filepath.Join(append([]string{next}, rest...)...)
			if missing {
				return real, "", nil
			}
			unread, err := filepath.Rel(dir, next)
			return real, filepath.Join(append([]string{unread}, rest...)...), err
		}
		if fi.Mode()&fs.ModeSymlink == 0 {
			real = next
			continue
		}
		if hops++; hops > 40 {
			return "", "", errors.New("too many links")
		}
		target, err := os.Readlink(next)
		if err != nil {
			return "", "", err
		}
		if filepath.IsAbs(target) {
			real = string(filepath.Separator)
		}
		rest = append(strings.Split(target, string(filepath.Separator)), rest...)
	}
	return real, "", nil
}

// linkBelow asks Docker, which reads the stack folder dir as root, whether
// a part of rel is a link. The container that has the folder is never
// started.
func linkBelow(ctx context.Context, cli *client.Client, proj *composetypes.Project, dir, rel string) (bool, error) {
	image, err := unstartedImage(ctx, cli, proj)
	if err != nil {
		return false, err
	}
	helper, err := docker.CreateHelper(ctx, cli, client.ContainerCreateOptions{
		Config: &container.Config{
			Image:  image,
			Cmd:    []string{"true"},
			Labels: map[string]string{LabelManaged: "true", "dockmesh.component": "link-check-helper"},
		},
		HostConfig: &container.HostConfig{Binds: []string{dir + ":/stack:ro"}, NetworkMode: "none"},
	})
	if err != nil {
		return false, err
	}
	defer docker.RemoveHelper(ctx, cli, helper.ID)
	at := "/stack"
	for _, part := range strings.Split(filepath.ToSlash(rel), "/") {
		if part == ".." {
			return true, nil
		}
		at += "/" + part
		res, err := cli.ContainerStatPath(ctx, helper.ID, client.ContainerStatPathOptions{Path: at})
		if cerrdefs.IsNotFound(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if res.Stat.Mode&fs.ModeSymlink != 0 {
			return true, nil
		}
	}
	return false, nil
}

// unstartedImage returns an image that is on the host, so the check works
// without a registry.
func unstartedImage(ctx context.Context, cli *client.Client, proj *composetypes.Project) (string, error) {
	images := []string{bindCopyHelperImage}
	for _, name := range slices.Sorted(maps.Keys(proj.Services)) {
		images = append(images, proj.Services[name].Image)
	}
	for _, img := range images {
		if img == "" {
			continue
		}
		if _, err := cli.ImageInspect(ctx, img); err == nil {
			return img, nil
		}
	}
	if err := docker.PullAnonymous(ctx, cli, bindCopyHelperImage); err != nil {
		return "", fmt.Errorf("pull helper image: %w", err)
	}
	return bindCopyHelperImage, nil
}
