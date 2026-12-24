package deploy

import (
	"context"
	"slices"

	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

// AddMountLinks adds the paths a deploy of snap with the override mounts
// through links out of the stack folder to snap. One nobody confirmed yet
// is in snap.Changed and needs a confirmation.
func AddMountLinks(ctx context.Context, globals GlobalVars, sm *stacks.Manager, snap *stacks.Snapshot, override string) error {
	env := snap.Detail.Env
	if globals != nil {
		vars, err := globals(ctx)
		if err != nil {
			return err
		}
		if env, err = MergeGlobalEnv(vars, env); err != nil {
			return err
		}
	}
	dir, err := sm.Dir(snap.Name)
	if err != nil {
		return err
	}
	links, err := compose.StackMountLinks(ctx, dir, snap.Name, env, override)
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
	snap.Changed = slices.Compact(snap.Changed)
	return nil
}
