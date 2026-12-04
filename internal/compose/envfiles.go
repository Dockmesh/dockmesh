package compose

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"strings"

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

// EnvFileRefs lists the env_file entries of the services in stackDir's
// compose.yaml merged with the override, without reading the files.
func EnvFileRefs(ctx context.Context, stackDir, stackName, envContent, overrideName string) ([]EnvFileRef, error) {
	files, err := openStackFiles(stackDir)
	if err != nil {
		return nil, err
	}
	defer files.Close()
	composeFiles := []string{filepath.Join(stackDir, "compose.yaml")}
	if overrideName != "" {
		if err := ValidateEnvironmentName(overrideName); err != nil {
			return nil, err
		}
		composeFiles = append(composeFiles, filepath.Join(stackDir, "compose."+overrideName+".yaml"))
	}
	proj, err := loadUnchecked(ctx, files, composeFiles, stackName, envContent, false)
	if err != nil {
		return nil, err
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
	return out, nil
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
