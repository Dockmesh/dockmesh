package compose

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/compose-spec/compose-go/v2/types"

	"github.com/dockmesh/dockmesh/internal/stacks"
)

// EnvFileError is a failure to parse an env_file. Its text may quote the
// file's content, so it must not reach anyone who may not read the values.
type EnvFileError struct{ err error }

func (e *EnvFileError) Error() string { return "resolve environment: " + e.err.Error() }
func (e *EnvFileError) Unwrap() error { return e.err }

// EnvFileRef is one env_file entry of a service. Path is slash-separated
// and relative to the stack folder, or as written when Outside is set.
type EnvFileRef struct {
	Service  string
	Path     string
	Required bool
	Format   string
	// Outside marks a path that is absolute, starts with ~ or leaves the
	// stack folder.
	Outside bool
}

// LoadForSwarm loads stackDir's compose.yaml merged with the override
// without resolving paths or reading any env or label file, and lists the
// env_file entries of its services.
func LoadForSwarm(ctx context.Context, stackDir, stackName, envContent, overrideName string) (*types.Project, []EnvFileRef, error) {
	files, err := openStackFiles(stackDir)
	if err != nil {
		return nil, nil, err
	}
	defer files.Close()
	proj, err := loadUnresolved(ctx, files, composeFiles(stackDir, overrideName), stackName, envContent, false)
	if err != nil {
		return nil, nil, err
	}
	var out []EnvFileRef
	for _, name := range slices.Sorted(maps.Keys(proj.Services)) {
		for _, ef := range proj.Services[name].EnvFiles {
			ref := EnvFileRef{Service: name, Path: ef.Path, Required: bool(ef.Required), Format: ef.Format}
			if strings.HasPrefix(ef.Path, "~") || !filepath.IsLocal(ef.Path) {
				ref.Outside = true
			} else {
				ref.Path = filepath.ToSlash(filepath.Clean(ef.Path))
			}
			out = append(out, ref)
		}
	}
	return proj, out, nil
}

// ResolveForSwarm is LoadForSwarm with paths and the services' environment
// resolved. env_file entries get their content from envFiles, by path in
// the stack folder, and are skipped when it has none; label files are not
// read. The contents are kept apart from stackDir, where include, extends
// and label_file could reach them.
func ResolveForSwarm(ctx context.Context, stackDir, stackName, envContent, overrideName string, envFiles map[string][]byte) (*types.Project, error) {
	files, err := openStackFiles(stackDir)
	if err != nil {
		return nil, err
	}
	defer files.Close()
	proj, err := loadUnresolved(ctx, files, composeFiles(stackDir, overrideName), stackName, envContent, true)
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "dockmesh-env-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	staged := map[string]string{}
	for path, content := range envFiles {
		f := filepath.Join(dir, strconv.Itoa(len(staged)))
		if err := os.WriteFile(f, content, 0o600); err != nil {
			return nil, err
		}
		staged[filepath.Join(files.dir, filepath.FromSlash(path))] = f
	}
	for name, svc := range proj.Services {
		var entries []types.EnvFile
		for _, ef := range svc.EnvFiles {
			if f, ok := staged[ef.Path]; ok {
				ef.Path = f
				entries = append(entries, ef)
			}
		}
		svc.EnvFiles = entries
		for i := range svc.PreStart {
			svc.PreStart[i].EnvFiles = nil
		}
		proj.Services[name] = svc
	}
	proj, err = proj.WithServicesEnvironmentResolved(true)
	if err != nil {
		return nil, &EnvFileError{err: err}
	}
	for _, svc := range proj.Services {
		if _, ok := svc.Environment[""]; ok {
			return nil, &EnvFileError{err: errors.New("variable without a name")}
		}
	}
	return proj, nil
}

func composeFiles(stackDir, overrideName string) []string {
	out := []string{filepath.Join(stackDir, "compose.yaml")}
	if overrideName != "" {
		out = append(out, filepath.Join(stackDir, "compose."+overrideName+".yaml"))
	}
	return out
}

// ReadStackFiles reads paths relative to stackDir with the limits of a
// compose load. Symlinks that leave the folder are not followed.
func ReadStackFiles(stackDir string, paths []string) (map[string]stacks.EnvFile, error) {
	files, err := openStackFiles(stackDir)
	if err != nil {
		return nil, err
	}
	defer files.Close()
	out := map[string]stacks.EnvFile{}
	for _, p := range paths {
		if _, ok := out[p]; ok {
			continue
		}
		b, err := files.read(filepath.Join(files.dir, filepath.FromSlash(p)))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			out[p] = stacks.EnvFile{Missing: true}
		case err != nil:
			out[p] = stacks.EnvFile{Err: err}
		default:
			out[p] = stacks.EnvFile{Content: b}
		}
	}
	return out, nil
}
