package compose

import (
	"context"
	"fmt"
	"path/filepath"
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
	return loadChecked(ctx, stackDir, []string{filepath.Join(stackDir, "compose.yaml")}, stackName, envContent, true)
}

// loadChecked loads the compose files in stackDir after checking every
// file they make compose-go read: include and extends targets before the
// load, env and label files before compose-go resolves them. All of them
// must be regular files inside stackDir.
//
// Without resolvePaths, relative paths stay as written and env and label
// files are checked but not read: the project is only re-serialised for a
// host that loads it again with its own checks.
func loadChecked(ctx context.Context, stackDir string, composeFiles []string, stackName, envContent string, resolvePaths bool) (*types.Project, error) {
	files, err := openStackFiles(stackDir)
	if err != nil {
		return nil, err
	}
	defer files.Close()
	proj, err := loadUnresolved(ctx, files, composeFiles, stackName, envContent, resolvePaths)
	if err != nil {
		return nil, err
	}
	if err := checkProjectFileRefs(files, proj, !resolvePaths); err != nil {
		return nil, err
	}
	if !resolvePaths {
		return proj, nil
	}
	proj, err = proj.WithServicesEnvironmentResolved(false)
	if err != nil {
		return nil, fmt.Errorf("resolve environment: %w", err)
	}
	proj, err = proj.WithServicesLabelsResolved(false)
	if err != nil {
		return nil, fmt.Errorf("resolve labels: %w", err)
	}
	return proj, nil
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
