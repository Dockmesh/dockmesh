package deploy

import (
	"context"

	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

// AddMountLinks adds the paths that a deploy of base, the content of
// compose.yaml, with the override mounts through links out of the stack
// folder to snap. One nobody confirmed yet is in snap.Changed and needs a
// confirmation.
func AddMountLinks(ctx context.Context, globals GlobalVars, sm *stacks.Manager, snap *stacks.Snapshot, base, override string) error {
	env, err := globals.Merge(ctx, snap.Detail.Env)
	if err != nil {
		return err
	}
	dir, err := sm.Dir(snap.Name)
	if err != nil {
		return err
	}
	links, err := compose.StackMountLinks(ctx, dir, snap.Name, env, override, []byte(base))
	if err != nil && override != "" {
		return err
	}
	if err != nil {
		return nil //nolint:nilerr // without an override the deploy loads the same bytes and says what is wrong
	}
	return sm.AddMountLinks(snap, links)
}
