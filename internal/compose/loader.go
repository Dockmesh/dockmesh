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
// name. Env vars are passed explicitly (never read from a .env file on disk)
// so the secrets service can decrypt .env.age into memory and hand us the
// plaintext without touching the filesystem.
func LoadProject(ctx context.Context, stackDir, stackName, envContent string) (*types.Project, error) {
	return loadChecked(ctx, stackDir, []string{filepath.Join(stackDir, "compose.yaml")}, stackName, envContent, loadForDeploy)
}

// loadMode says what becomes of a loaded project.
type loadMode int

const (
	// loadForDeploy resolves paths, environment and labels.
	loadForDeploy loadMode = iota
	// loadForMerge resolves them too, but the project is re-serialised and
	// loaded again from a staging directory that holds only compose.yaml
	// and .env, so no reference to another env or label file is left.
	loadForMerge
	// loadRelative keeps relative paths as written; env and label files are
	// checked but not read. The project is re-serialised for a host that
	// loads it again with its own checks.
	loadRelative
)

// loadChecked loads the compose files in stackDir after checking every
// file they make compose-go read: include and extends targets before the
// load, env and label files before compose-go resolves them. All of them
// must be regular files inside stackDir. The stack's own .env is never
// read from disk, where it is usually encrypted: an env_file entry naming
// it gets envContent.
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
	if err := checkProjectFileRefs(files, proj, mode == loadRelative, envContent != ""); err != nil {
		return nil, err
	}
	if mode == loadRelative {
		return proj, nil
	}
	return resolveSpecs(proj, filepath.Join(files.dir, ".env"), envContent, mode == loadForMerge)
}

// resolveSpecs reads the env and label files of every service. Entries
// naming ownEnv, the stack's .env, are read from envContent. For a merge,
// a service with no other env file keeps ".env" for the second load, which
// then resolves its values once instead of interpolating them twice; env
// and label files are dropped from all others.
func resolveSpecs(proj *types.Project, ownEnv, envContent string, merge bool) (*types.Project, error) {
	staged, cleanup, err := stageOwnEnv(envContent)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	type unresolved struct {
		env   types.MappingWithEquals
		files []types.EnvFile
	}
	var deferred []*unresolved
	eachSpec(proj, func(spec *types.ContainerSpec) {
		var d *unresolved
		others := slices.ContainsFunc(spec.EnvFiles, func(ef types.EnvFile) bool { return ef.Path != ownEnv })
		if merge && len(spec.EnvFiles) > 0 && !others {
			d = &unresolved{env: spec.Environment, files: slices.Clone(spec.EnvFiles)}
			for i := range d.files {
				d.files[i].Path = ".env"
			}
			spec.EnvFiles = nil
		}
		deferred = append(deferred, d)
		for i := range spec.EnvFiles {
			if spec.EnvFiles[i].Path == ownEnv {
				spec.EnvFiles[i].Path = staged
			}
		}
	})
	proj, err = proj.WithServicesEnvironmentResolved(merge)
	if err != nil {
		return nil, fmt.Errorf("resolve environment: %w", err)
	}
	proj, err = proj.WithServicesLabelsResolved(merge)
	if err != nil {
		return nil, fmt.Errorf("resolve labels: %w", err)
	}
	i := 0
	eachSpec(proj, func(spec *types.ContainerSpec) {
		if d := deferred[i]; d != nil {
			spec.Environment, spec.EnvFiles = d.env, d.files
		}
		i++
	})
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
	return proj, nil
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
