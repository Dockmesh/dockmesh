package compose

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/compose-spec/compose-go/v2/types"
	"gopkg.in/yaml.v3"
)

// ErrEnvironmentNotFound is returned by MergeEnvironment when the
// caller requested an override that doesn't have a corresponding
// `compose.<name>.yaml` next to the base compose file.
var ErrEnvironmentNotFound = errors.New("environment override not found")

// envFilePattern matches the compose.<env>.yaml override filenames we
// recognise. Anchored so only that exact shape counts; we don't pick
// up `compose.yaml` itself or random `compose.foo.bar.yaml` variants.
//
// Allowed env names: lowercase letters, digits, dashes, underscores.
// Enforced at both write-time (API validation) and read-time
// (discovery) so names stay filesystem-safe across the OS targets
// Dockmesh runs on.
var envFilePattern = regexp.MustCompile(`^compose\.([a-z0-9][a-z0-9_-]*)\.yaml$`)

// DiscoverEnvironments scans a stack directory and returns every
// override name that has a `compose.<name>.yaml` file on disk, sorted
// alphabetically. Empty slice means the stack only has the base file.
// P.12.8.
func DiscoverEnvironments(stackDir string) ([]string, error) {
	entries, err := os.ReadDir(stackDir)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0)
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		m := envFilePattern.FindStringSubmatch(e.Name())
		if m == nil {
			continue
		}
		out = append(out, m[1])
	}
	sort.Strings(out)
	return out, nil
}

// IsEnvironmentFile reports whether name is a compose.<env>.yaml override.
func IsEnvironmentFile(name string) bool { return envFilePattern.MatchString(name) }

// ValidateEnvironmentName enforces the naming rules DiscoverEnvironments
// relies on. Callers hitting the set-active-environment endpoint get a
// 400 instead of writing a garbage name into the meta file.
func ValidateEnvironmentName(name string) error {
	if name == "" {
		return nil // empty means "no override" — always allowed
	}
	if !envFilePattern.MatchString("compose." + name + ".yaml") {
		return fmt.Errorf("invalid environment name %q (allowed: lowercase letters, digits, '-' and '_')", name)
	}
	return nil
}

// MergeEnvironment loads compose.yaml optionally overlaid with
// compose.<overrideName>.yaml via compose-go's native multi-file merge,
// and returns the resulting project plus its re-serialised YAML.
//
// The re-serialised YAML is what the host abstraction ships to the
// deploy target (local or agent) — downstream code sees a single
// flattened compose file and doesn't need to know about overrides.
// With keepRelative, relative paths stay relative, so the deploying host
// resolves them against its own stack directory as it does for a plain
// compose.yaml. Without it they are resolved against stackDir, for hosts
// that would resolve them against their staging copy instead; only
// env_file .env stays relative, and other env and label files are refused
// (optional env files are dropped).
//
// When overrideName is empty or no matching file exists, returns an
// error for the "requested-but-missing" case (caller bug); the "not
// requested" case just loads the base.
func MergeEnvironment(ctx context.Context, stackDir, stackName, envContent, overrideName string, keepRelative bool) (*types.Project, string, error) {
	files, err := composeFilesWithOverride(stackDir, overrideName)
	if err != nil {
		return nil, "", err
	}
	mode := loadForMerge
	if keepRelative {
		mode = loadRelative
	}
	proj, err := loadChecked(ctx, stackDir, files, stackName, envContent, mode)
	if err != nil {
		return nil, "", err
	}
	merged, err := marshalMerged(proj)
	if err != nil {
		return nil, "", err
	}
	return proj, merged, nil
}

// marshalMerged serialises a project whose variables are already filled in.
// The deploying host interpolates the values again, but not the mapping
// keys, so every $ in a value is escaped.
func marshalMerged(proj *types.Project) (string, error) {
	out, err := proj.MarshalYAML()
	if err != nil {
		return "", fmt.Errorf("marshal merged yaml: %w", err)
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(out, &doc); err != nil {
		return "", fmt.Errorf("marshal merged yaml: %w", err)
	}
	escapeDollars(&doc, false)
	if out, err = yaml.Marshal(&doc); err != nil {
		return "", fmt.Errorf("marshal merged yaml: %w", err)
	}
	return strings.TrimRight(string(out), "\n") + "\n", nil
}

func escapeDollars(n *yaml.Node, key bool) {
	if n.Kind == yaml.ScalarNode {
		if !key {
			n.Value = strings.ReplaceAll(n.Value, "$", "$$")
		}
		// yaml.v3 writes a block scalar in a list with the wrong indent
		// when its first line is blank or indented.
		if strings.Contains(n.Value, "\n") {
			n.Style = yaml.DoubleQuotedStyle
		}
	}
	for i, c := range n.Content {
		escapeDollars(c, n.Kind == yaml.MappingNode && i%2 == 0)
	}
}

// composeFilesWithOverride returns the paths of compose.yaml and, when an
// override is named, its file, which must exist.
func composeFilesWithOverride(stackDir, overrideName string) ([]string, error) {
	if err := ValidateEnvironmentName(overrideName); err != nil {
		return nil, err
	}
	files := composeFiles(stackDir, overrideName)
	if overrideName == "" {
		return files, nil
	}
	root, err := os.OpenRoot(stackDir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	overlay := files[len(files)-1]
	if _, err := root.Stat(filepath.Base(overlay)); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s", ErrEnvironmentNotFound, overlay)
		}
		return nil, refused("%s: %v", filepath.Base(overlay), err)
	}
	return files, nil
}

// LoadVolumes returns the top-level volumes of the stack's compose.yaml
// merged with the override. Env and label files can't declare volumes, so
// they are neither read nor checked: one that a deploy would refuse must
// not stop a backup.
func LoadVolumes(ctx context.Context, stackDir, stackName, envContent, overrideName string) (types.Volumes, error) {
	composePaths, err := composeFilesWithOverride(stackDir, overrideName)
	if err != nil {
		return nil, err
	}
	files, err := openStackFiles(stackDir)
	if err != nil {
		return nil, err
	}
	defer files.Close()
	proj, err := loadUnresolved(ctx, files, composePaths, stackName, envContent, true)
	if err != nil {
		return nil, err
	}
	return proj.Volumes, nil
}

// MergeEnvironmentContent is MergeEnvironment on file contents already
// read and checked: the base and the override are merged in a staging
// directory holding those two files and the referenced files ctx
// carries. Without keepRelative, relative paths are pointed at stackDir
// again.
func MergeEnvironmentContent(ctx context.Context, stackDir, stackName, envContent, overrideName string, base, overlay []byte, keepRelative bool) (string, error) {
	if err := ValidateEnvironmentName(overrideName); err != nil {
		return "", err
	}
	if overrideName == "" {
		return "", errors.New("no environment override given")
	}
	if overlay == nil {
		return "", fmt.Errorf("%w: compose.%s.yaml", ErrEnvironmentNotFound, overrideName)
	}
	staged, cleanup, err := NewStagingDir("", "dockmesh-merge-"+stackName+"-")
	if err != nil {
		return "", err
	}
	defer cleanup()
	if err := os.WriteFile(filepath.Join(staged, "compose.yaml"), base, 0o600); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(staged, "compose."+overrideName+".yaml"), overlay, 0o600); err != nil {
		return "", err
	}
	if err := StageStackFiles(ctx, staged); err != nil {
		return "", err
	}
	proj, merged, err := MergeEnvironment(ctx, staged, stackName, envContent, overrideName, keepRelative)
	if err != nil {
		return "", err
	}
	if keepRelative {
		return merged, nil
	}
	RebaseStagedPaths(proj, staged, stackDir)
	return marshalMerged(proj)
}
