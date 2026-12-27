package deploy

import (
	"context"
	"errors"
	"maps"
	"slices"

	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

// AddReferencedFiles reads the files besides compose.yaml, the override and
// .env that a host deploy of base with the override reads (include,
// extends, env_file, label_file) into snap, once. Their checksums join
// those of the tracked files: one nobody confirmed yet, or that changed or
// disappeared outside Dockmesh (by a container that mounts the stack
// folder, for example), is in snap.Changed and needs a confirmation. So is
// a path the containers mount through a link out of the stack folder. If
// the load fails, no file is added and the deploy reports why. Only the
// file limit is an error here: a deploy doesn't notice optional files that
// were left out because of it.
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
	snap.MissingFile = nil
	if compose.IsMissingFile(err) {
		snap.MissingFile = err
	}
	if lerr := sm.AddMountLinks(snap, links); lerr != nil {
		return lerr
	}
	if errors.Is(err, compose.ErrFileLimit) {
		return err
	}
	if err != nil {
		return nil //nolint:nilerr // the deploy loads the same files and says what is wrong
	}
	if len(refs) == 0 {
		return nil
	}
	files := maps.Clone(snap.EnvFiles)
	if files == nil {
		files = map[string]stacks.EnvFile{}
	}
	maps.Copy(files, refs)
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
	return compose.WithStackFiles(compose.WithMissingFile(ctx, snap.MissingFile), stacks.ReadableFiles(snap.EnvFiles))
}
