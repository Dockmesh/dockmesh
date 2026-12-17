package compose

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/compose-spec/compose-go/v2/cli"
	"github.com/compose-spec/compose-go/v2/consts"
	"github.com/compose-spec/compose-go/v2/loader"
	"github.com/compose-spec/compose-go/v2/types"
)

// LoadProject parses <stackDir>/compose.yaml with stackName as the project
// name. Env vars are passed explicitly, so the stack's .env may be stored
// encrypted; the plaintext is only written to a private temporary file, for
// an env_file entry that names .env.
func LoadProject(ctx context.Context, stackDir, stackName, envContent string) (*types.Project, error) {
	return loadChecked(ctx, stackDir, []string{filepath.Join(stackDir, "compose.yaml")}, stackName, envContent, loadForDeploy)
}

// loadMode says what becomes of a loaded project.
type loadMode int

const (
	// loadForDeploy resolves paths, environment and labels.
	loadForDeploy loadMode = iota
	// loadForMerge resolves paths only. The project is re-serialised and
	// loaded again from a staging directory that holds only compose.yaml
	// and .env, so it may name no other env or label file.
	loadForMerge
	// loadRelative keeps relative paths as written; env and label files are
	// checked but not read. The project is re-serialised for a host that
	// loads it again with its own checks.
	loadRelative
)

// loadChecked loads the compose files in stackDir. Include and extends
// targets must be regular files inside stackDir and are checked before the
// load. The same goes for env and label files, except that loadForMerge
// refuses them without looking. The stack's own .env is usually stored
// encrypted, so an env_file entry naming it never opens the file:
// loadForDeploy uses envContent for it.
func loadChecked(ctx context.Context, stackDir string, composeFiles []string, stackName, envContent string, mode loadMode) (*types.Project, error) {
	files, err := openStackFiles(stackDir)
	if err != nil {
		return nil, err
	}
	defer files.Close()
	proj, err := loadUnresolved(ctx, files, composeFiles, stackName, envContent, mode != loadRelative)
	if err != nil {
		return nil, err
	}
	if mode == loadForMerge {
		return proj, keepOwnEnvOnly(files, proj)
	}
	if err := checkProjectFileRefs(files, proj, mode == loadRelative); err != nil {
		return nil, err
	}
	if mode == loadRelative {
		return proj, nil
	}
	return resolveSpecs(proj, files.ownEnv(), envContent)
}

// keepOwnEnvOnly points env_file entries for the stack's .env at the .env of
// the directory the project is loaded from next. Other env files are
// refused, or dropped when optional, and label files are refused.
func keepOwnEnvOnly(files *stackFiles, proj *types.Project) error {
	var err error
	eachSpec(proj, func(spec *types.ContainerSpec) {
		var kept []types.EnvFile
		for _, ef := range spec.EnvFiles {
			switch {
			case ef.Path == files.ownEnv():
				ef.Path = ".env"
				kept = append(kept, ef)
			case bool(ef.Required) && err == nil:
				err = files.notRead("env_file", ef.Path, useOwnEnv)
			}
		}
		spec.EnvFiles = kept
		if len(spec.LabelFiles) > 0 && err == nil {
			err = files.notRead("label_file", spec.LabelFiles[0], inlineLabels)
		}
	})
	return err
}

// resolveSpecs reads the env and label files of every service; entries
// naming ownEnv, the stack's .env, get envContent.
func resolveSpecs(proj *types.Project, ownEnv, envContent string) (*types.Project, error) {
	var own []*types.EnvFile
	eachSpec(proj, func(spec *types.ContainerSpec) {
		for i := range spec.EnvFiles {
			if spec.EnvFiles[i].Path == ownEnv {
				own = append(own, &spec.EnvFiles[i])
			}
		}
	})
	if len(own) > 0 {
		staged, cleanup, err := stageOwnEnv(envContent)
		if err != nil {
			return nil, err
		}
		defer cleanup()
		for _, ef := range own {
			ef.Path = staged
		}
	}
	proj, err := proj.WithServicesEnvironmentResolved(false)
	if err != nil {
		return nil, errEnvFileInvalid
	}
	proj, err = proj.WithServicesLabelsResolved(false)
	if err != nil {
		// Like errEnvFileInvalid, without the parser's error.
		return nil, refused("a label_file can't be parsed; every line must be KEY=VALUE")
	}
	return proj, nil
}

// stageOwnEnv writes the stack's environment to a private file for
// compose-go, which reads env files only by path.
func stageOwnEnv(content string) (string, func(), error) {
	dir, err := os.MkdirTemp("", "dockmesh-env-")
	if err != nil {
		return "", nil, err
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	f := filepath.Join(dir, ".env")
	if err := os.WriteFile(f, []byte(content), 0o600); err != nil {
		cleanup()
		return "", nil, err
	}
	return f, cleanup, nil
}

// eachSpec calls fn for every service and its pre_start hooks, in a fixed
// order.
func eachSpec(proj *types.Project, fn func(*types.ContainerSpec)) {
	for _, name := range slices.Sorted(maps.Keys(proj.Services)) {
		svc := proj.Services[name]
		fn(&svc.ContainerSpec)
		for i := range svc.PreStart {
			fn(&svc.PreStart[i].ContainerSpec)
		}
		proj.Services[name] = svc
	}
}

// loadUnresolved loads the project without checking or reading env and
// label files; include and extends targets are checked.
func loadUnresolved(ctx context.Context, files *stackFiles, composeFiles []string, stackName, envContent string, resolvePaths bool) (*types.Project, error) {
	abs := make([]string, len(composeFiles))
	for i, f := range composeFiles {
		p, err := filepath.Abs(f)
		if err != nil {
			return nil, err
		}
		abs[i] = p
	}
	envSlice := parseEnvContent(envContent)
	opts, err := cli.NewProjectOptions(
		abs,
		cli.WithName(stackName),
		cli.WithWorkingDirectory(files.dir),
		cli.WithEnv(envSlice),
		cli.WithResolvedPaths(resolvePaths),
		cli.WithoutEnvironmentResolution,
		cli.WithLoadOptions(func(o *loader.Options) { o.SkipResolveLabels = true }),
	)
	if err != nil {
		return nil, fmt.Errorf("project options: %w", err)
	}
	if EngineOf(ctx) == EngineCompose {
		if err := cli.WithDefaultProfiles()(opts); err != nil {
			return nil, err
		}
	}
	env := opts.Environment.Clone()
	env[consts.ComposeProjectName] = stackName
	w := &refWalker{files: files, name: stackName, seen: map[string]bool{}}
	for _, f := range abs {
		if err := w.walk(ctx, f, files.dir, env, false); err != nil {
			return nil, err
		}
	}
	proj, err := opts.LoadProject(ctx)
	if err != nil {
		return nil, fmt.Errorf("load project: %w", err)
	}
	if EngineOf(ctx) != EngineCompose {
		if err := restoreRestart(ctx, opts, proj); err != nil {
			return nil, err
		}
	}
	return proj, nil
}

// restoreRestart puts back the restart: of the file where compose-go merged
// deploy.restart_policy into it. Only docker compose does that: the classic
// engine reports the key as ignored, and a Swarm has its own policy.
func restoreRestart(ctx context.Context, opts *cli.ProjectOptions, proj *types.Project) error {
	if !slices.ContainsFunc(slices.Collect(maps.Values(proj.Services)), func(svc types.ServiceConfig) bool {
		return svc.Deploy != nil && svc.Deploy.RestartPolicy != nil
	}) {
		return nil
	}
	if err := cli.WithLoadOptions(func(o *loader.Options) { o.SkipNormalization = true })(opts); err != nil {
		return err
	}
	model, err := opts.LoadModel(ctx)
	if err != nil {
		return fmt.Errorf("load project: %w", err)
	}
	services, _ := model["services"].(map[string]any)
	for name, svc := range proj.Services {
		if svc.Deploy == nil || svc.Deploy.RestartPolicy == nil {
			continue
		}
		written, _ := services[name].(map[string]any)
		svc.Restart, _ = written["restart"].(string)
		proj.Services[name] = svc
	}
	return nil
}

// parseEnvContent turns a .env file string into the KEY=VALUE slice that
// compose-go expects. Comment lines (#...) and blank lines are skipped.
// Only simple KEY=VALUE form is supported — no export keyword, no quoting
// rules beyond what compose-go does with the values.
func parseEnvContent(s string) []string {
	if s == "" {
		return nil
	}
	var out []string
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if !strings.Contains(line, "=") {
			continue
		}
		out = append(out, line)
	}
	return out
}
