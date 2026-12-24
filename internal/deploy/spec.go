package deploy

import (
	"context"
	"fmt"

	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/envfile"
	"github.com/dockmesh/dockmesh/internal/globalenv"
	"github.com/dockmesh/dockmesh/internal/scaling"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

// GlobalVars lists the global environment variables; nil means none.
type GlobalVars func(context.Context) ([]globalenv.Var, error)

// Merge is MergeGlobalEnv with the variables g lists now.
func (g GlobalVars) Merge(ctx context.Context, stackEnv string) (string, error) {
	if g == nil {
		return stackEnv, nil
	}
	vars, err := g(ctx)
	if err != nil {
		return "", fmt.Errorf("read global environment: %w", err)
	}
	return MergeGlobalEnv(vars, stackEnv)
}

// Spec is what a deploy hands to the host: the compose file with the
// stack's active override merged in and the .env behind the globals.
type Spec struct {
	Compose  string
	Env      string
	Override string
}

// MergeGlobalEnv puts the global variables in front of the stack's .env,
// so a stack line with the same key wins. They count only for ${VAR}: the
// host keeps them out of env_file: .env. A secret that can't be decrypted
// fails the deploy instead of falling back to a compose default.
func MergeGlobalEnv(vars []globalenv.Var, stackEnv string) (string, error) {
	globals := make([]string, 0, len(vars))
	for _, v := range vars {
		if v.Unreadable {
			return "", fmt.Errorf("global variable %s can't be decrypted; check the secrets key or set the value again", v.Key)
		}
		globals = append(globals, v.Key+"="+v.Value)
	}
	return envfile.WithGlobals(globals, stackEnv), nil
}

// ActiveOverride is the default environment override from the stack's
// meta file, "" when there is none.
func ActiveOverride(dir string) string {
	meta, err := scaling.LoadMeta(dir)
	if err != nil || meta == nil {
		return ""
	}
	return meta.ActiveEnvironment
}

// Resolve builds the spec for deploys that run without a request, such as
// git auto-deploys and migrations: globals plus the stack's default
// override, the same as a manual deploy without ?environment.
// keepRelative: see compose.MergeEnvironment.
func Resolve(ctx context.Context, globals GlobalVars, dir, name, baseCompose, stackEnv string, keepRelative bool) (Spec, error) {
	env, err := globals.Merge(ctx, stackEnv)
	if err != nil {
		return Spec{}, err
	}
	spec := Spec{Compose: baseCompose, Env: env, Override: ActiveOverride(dir)}
	if spec.Override == "" {
		return spec, nil
	}
	overlay, err := stacks.ReadOverride(dir, spec.Override)
	if err != nil {
		return Spec{}, fmt.Errorf("environment %s: %w", spec.Override, err)
	}
	refs, _, err := compose.ReferencedFiles(ctx, dir, name, spec.Env, spec.Override, []byte(baseCompose), overlay)
	if err != nil {
		return Spec{}, fmt.Errorf("environment %s: %w", spec.Override, err)
	}
	merged, err := compose.MergeEnvironmentContent(compose.WithStackFiles(ctx, stacks.ReadableFiles(refs)), dir, name, spec.Env, spec.Override, []byte(baseCompose), overlay, keepRelative)
	if err != nil {
		return Spec{}, fmt.Errorf("environment %s: %w", spec.Override, err)
	}
	spec.Compose = merged
	return spec, nil
}

// ResolveSnapshot is Resolve on stack files read and checked once: the
// override comes from the snapshot's meta file and is merged from the
// snapshot's bytes, and it must be the one the last manual deploy
// confirmed, so nothing is read from the stack directory a second time.
func ResolveSnapshot(ctx context.Context, globals GlobalVars, sm *stacks.Manager, dir string, snap *stacks.Snapshot, keepRelative bool) (Spec, error) {
	env, err := globals.Merge(ctx, snap.Detail.Env)
	if err != nil {
		return Spec{}, err
	}
	spec := Spec{Compose: snap.Detail.Compose, Env: env, Override: snap.ActiveOverride}
	if spec.Override == "" {
		return spec, nil
	}
	if err := sm.CheckSnapshotOverride(snap, spec.Override); err != nil {
		return Spec{}, err
	}
	merged, err := compose.MergeEnvironmentContent(ctx, dir, snap.Name, spec.Env, spec.Override, []byte(snap.Detail.Compose), snap.OverrideFile, keepRelative)
	if err != nil {
		return Spec{}, fmt.Errorf("environment %s: %w", spec.Override, err)
	}
	spec.Compose = merged
	return spec, nil
}
