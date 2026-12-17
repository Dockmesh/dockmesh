package deploy

import (
	"context"
	"fmt"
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
// example), is in snap.Changed and needs a confirmation. A file a load
// refuses is left out; the deploy reports it.
func AddReferencedFiles(ctx context.Context, globals GlobalVars, sm *stacks.Manager, snap *stacks.Snapshot, base []byte, override string, overlay []byte) error {
	env := snap.Detail.Env
	if globals != nil {
		vars, err := globals(ctx)
		if err != nil {
			return fmt.Errorf("read global environment: %w", err)
		}
		if env, err = MergeGlobalEnv(vars, snap.Detail.Env); err != nil {
			return err
		}
	}
	dir, err := sm.Dir(snap.Name)
	if err != nil {
		return err
	}
	refs, err := compose.ReferencedFiles(ctx, dir, snap.Name, env, override, base, overlay)
	if err != nil || len(refs) == 0 {
		return nil //nolint:nilerr // the deploy loads the same files and says what is wrong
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
