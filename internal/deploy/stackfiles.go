package deploy

import (
	"context"
	"maps"
	"slices"

	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

// AddReferencedFiles reads the files besides compose.yaml, the override and
// .env that a host deploy of base with the override reads (include,
// extends, env_file, label_file) into snap, once. Their checksums join
// those of the tracked files: one nobody confirmed yet, or that changed
// outside Dockmesh (by a container that mounts the stack folder, for
// example), is in snap.Changed and needs a confirmation. So is a path the
// containers mount through a link out of the stack folder. A file a load
// refuses is left out; the deploy reports it.
func AddReferencedFiles(ctx context.Context, globals GlobalVars, sm *stacks.Manager, snap *stacks.Snapshot, base []byte, override string, overlay []byte) error {
	env, err := globals.Merge(ctx, snap.Detail.Env)
	if err != nil {
		return err
	}
	dir, err := sm.Dir(snap.Name)
	if err != nil {
		return err
	}
	refs, links, err := compose.ReferencedFiles(ctx, dir, snap.Name, env, override, base, overlay)
	if err != nil {
		return nil //nolint:nilerr // the deploy loads the same files and says what is wrong
	}
	mounted := make([]stacks.Link, 0, len(links))
	for _, l := range links {
		mounted = append(mounted, stacks.MountLink(l.Path, l.Target))
	}
	if err := sm.AddMountLinks(snap, mounted); err != nil {
		return err
	}
	if len(refs) == 0 {
		snap.Changed = slices.Compact(snap.Changed)
		return nil
	}
	files := maps.Clone(snap.EnvFiles)
	if files == nil {
		files = map[string]stacks.EnvFile{}
	}
	for p, b := range refs {
		files[p] = stacks.EnvFile{Content: b}
	}
	if err := sm.AddEnvFiles(snap, files); err != nil {
		return err
	}
	snap.Changed = slices.Compact(snap.Changed)
	return nil
}

// WithSnapshotFiles is ctx carrying the referenced files of snap, so a host
// deploys from the bytes that were checked.
func WithSnapshotFiles(ctx context.Context, snap *stacks.Snapshot) context.Context {
	if snap == nil {
		return ctx
	}
	files := map[string][]byte{}
	for p, f := range snap.EnvFiles {
		if !f.Missing && f.Err == nil {
			files[p] = f.Content
		}
	}
	return compose.WithStackFiles(ctx, files)
}
