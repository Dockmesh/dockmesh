package scaling

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

// Verdict is what the auto-scaler may do with a stack. Rules is nil when
// the stack has no enabled rules or Pause is set. Files holds the stack
// files the verdict was made on; a scale builds from Files.Detail and
// Files.EnvFiles only.
type Verdict struct {
	Rules *ScalingConfig
	Pause *stacks.ScalerPause
	Files *stacks.Snapshot
}

// Check reads the stack files of name once and returns its rules when the
// auto-scaler may act on them. It pauses the stack instead while the files
// changed outside Dockmesh, the default override was not confirmed by a
// manual deploy or the rules don't validate: a replica is built from the
// files on disk with nobody there to review them. So does a stack whose
// referenced files are over the limit. ctx carries the engine of its host.
func Check(ctx context.Context, sm *stacks.Manager, name string) (Verdict, error) {
	dir, err := sm.Dir(name)
	if err != nil {
		return Verdict{}, err
	}
	if _, err := os.Lstat(filepath.Join(dir, stacks.MetaFileName)); errors.Is(err, os.ErrNotExist) {
		return Verdict{}, nil
	}
	snap, err := sm.Snapshot(name)
	if err != nil {
		return Verdict{}, err
	}
	v := Verdict{Files: snap}
	if snap.Meta == nil {
		return v, nil
	}
	var meta MetaFile
	if err := json.Unmarshal(snap.Meta, &meta); err != nil {
		v.Pause = &stacks.ScalerPause{Reason: stacks.PauseInvalidRules, Error: "parse " + stacks.MetaFileName + ": " + err.Error()}
		if len(snap.Changed) > 0 {
			v.Pause = &stacks.ScalerPause{Reason: stacks.PauseModifiedOutside, Files: snap.Changed}
		}
		return v, nil //nolint:nilerr // a meta file that doesn't parse pauses the stack
	}
	if meta.Scaling == nil || !meta.Scaling.Enabled || len(meta.Scaling.Rules) == 0 {
		return v, nil
	}
	refs, links, err := compose.ReferencedFiles(ctx, dir, name, snap.Detail.Env, "", []byte(snap.Detail.Compose), nil)
	// Any other error means the compose file didn't load; a scale says why.
	if errors.Is(err, compose.ErrFileLimit) {
		v.Pause = &stacks.ScalerPause{Reason: stacks.PauseFileLimit, Error: err.Error()}
		return v, nil
	}
	if err := sm.AddMountLinks(snap, links); err != nil {
		return Verdict{}, err
	}
	// The names are those of compose.yaml alone, so a deploy with an override
	// or global variables may never have confirmed one of them. A pause for
	// it could not be cleared by deploying.
	confirmed, err := sm.ConfirmedEnvFiles(name)
	if err != nil {
		return Verdict{}, err
	}
	maps.DeleteFunc(refs, func(f string, _ stacks.EnvFile) bool { return !slices.Contains(confirmed, f) })
	if len(refs) > 0 {
		if err := sm.AddEnvFiles(snap, refs); err != nil {
			return Verdict{}, err
		}
	}
	if len(snap.Changed) > 0 {
		v.Pause = &stacks.ScalerPause{Reason: stacks.PauseModifiedOutside, Files: snap.Changed}
		return v, nil
	}
	if err := meta.Scaling.Validate(); err != nil {
		v.Pause = &stacks.ScalerPause{Reason: stacks.PauseInvalidRules, Error: err.Error()}
		return v, nil //nolint:nilerr // invalid rules pause the stack
	}
	if err := sm.CheckOverride(name, meta.ActiveEnvironment); err != nil {
		if !errors.Is(err, stacks.ErrOverrideUnconfirmed) {
			v.Pause = &stacks.ScalerPause{Reason: stacks.PauseInvalidRules, Error: err.Error()}
			return v, nil
		}
		v.Pause = &stacks.ScalerPause{Reason: stacks.PauseOverrideUnconfirmed, Override: meta.ActiveEnvironment}
		return v, nil
	}
	v.Rules = meta.Scaling
	return v, nil
}
