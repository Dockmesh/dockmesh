package compose

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"

	"github.com/dockmesh/dockmesh/internal/stacks"
)

// ReferencedFiles returns the files besides compose.yaml, the override and
// the stack's .env that a deploy of base (and overlay, the content of
// compose.<overrideName>.yaml) reads from stackDir: include and extends
// targets, env_file and label_file entries. Keys are paths relative to
// stackDir with forward slashes. The project is loaded in a private staging
// copy; each file it needs is read once from stackDir with the checks of a
// load (regular file inside the folder, size limits), and those bytes are
// returned, so a deploy uses exactly what was listed. An optional env_file
// that is missing or can't be read is listed as such. links are the paths in
// stackDir the containers mount through a link that leads out of it, also
// with an error about a referenced file.
func ReferencedFiles(ctx context.Context, stackDir, stackName, envContent, overrideName string, base, overlay []byte) (refs map[string]stacks.EnvFile, links []stacks.Link, err error) {
	if err := ValidateEnvironmentName(overrideName); err != nil {
		return nil, nil, err
	}
	live, err := openStackFiles(stackDir)
	if err != nil {
		return nil, nil, err
	}
	defer live.Close()
	staged, cleanup, err := NewStagingDir("", "dockmesh-refs-"+stackName+"-")
	if err != nil {
		return nil, nil, err
	}
	defer cleanup()
	own := map[string]bool{"compose.yaml": true, ".env": true}
	if err := os.WriteFile(filepath.Join(staged, "compose.yaml"), base, 0o600); err != nil {
		return nil, nil, err
	}
	if overrideName != "" {
		if overlay == nil {
			return nil, nil, fmt.Errorf("%w: compose.%s.yaml", ErrEnvironmentNotFound, overrideName)
		}
		name := "compose." + overrideName + ".yaml"
		own[name] = true
		if err := os.WriteFile(filepath.Join(staged, name), overlay, 0o600); err != nil {
			return nil, nil, err
		}
	}
	files, err := openStackFiles(staged)
	if err != nil {
		return nil, nil, err
	}
	defer files.Close()
	files.from, files.fetched, files.skipped = live, map[string][]byte{}, map[string]stacks.EnvFile{}
	composeFiles := composeFiles(files.dir, overrideName)
	proj, err := loadUnresolved(ctx, files, composeFiles, stackName, envContent, false)
	if err != nil {
		return nil, nil, err
	}
	links = mountLinksOf(stackDir, proj)
	if err := checkProjectFileRefs(files, proj, true); err != nil {
		return nil, links, err
	}
	out := map[string]stacks.EnvFile{}
	for p, b := range files.fetched {
		if !own[p] {
			out[p] = stacks.EnvFile{Content: b}
		}
	}
	maps.Copy(out, files.skipped)
	return out, links, nil
}

type stackFilesCtxKey struct{}

// WithStackFiles hands a deploy the content of the files ReferencedFiles
// listed, as read once when the deploy checked the stack. Empty files
// replace those of another stack ctx may carry.
func WithStackFiles(ctx context.Context, files map[string][]byte) context.Context {
	if len(files) == 0 && StackFilesOf(ctx) == nil {
		return ctx
	}
	return context.WithValue(ctx, stackFilesCtxKey{}, files)
}

// StackFilesOf returns the files set with WithStackFiles.
func StackFilesOf(ctx context.Context) map[string][]byte {
	files, _ := ctx.Value(stackFilesCtxKey{}).(map[string][]byte)
	return files
}

type missingFileCtxKey struct{}

// WithMissingFile carries the error ReferencedFiles returned for a file the
// stack folder doesn't have, nil for none. No file is staged then, so a
// load of the staged copy fails on whichever reference it meets first; it
// returns err instead.
func WithMissingFile(ctx context.Context, err error) context.Context {
	if err == nil && missingStackFile(ctx) == nil {
		return ctx
	}
	return context.WithValue(ctx, missingFileCtxKey{}, &err)
}

func missingStackFile(ctx context.Context) error {
	if p, ok := ctx.Value(missingFileCtxKey{}).(*error); ok {
		return *p
	}
	return nil
}

// HasMissingFile reports whether ctx carries an error from WithMissingFile.
func HasMissingFile(ctx context.Context) bool { return missingStackFile(ctx) != nil }

// StageStackFiles writes the files of ctx into a staging directory, so the
// load of the staged compose file finds them where the stack folder has
// them. Paths come from ReferencedFiles; one that would leave dir is
// refused.
func StageStackFiles(ctx context.Context, dir string) error {
	files := StackFilesOf(ctx)
	if len(files) == 0 {
		return nil
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, p := range slices.Sorted(maps.Keys(files)) {
		if !filepath.IsLocal(filepath.FromSlash(p)) {
			return refused("%s is outside the stack folder", p)
		}
		if d := path.Dir(p); d != "." {
			if err := root.MkdirAll(filepath.FromSlash(d), 0o700); err != nil {
				return fmt.Errorf("stage %s: %w", p, err)
			}
		}
		if err := writeNew(root, filepath.FromSlash(p), files[p]); err != nil {
			return fmt.Errorf("stage %s: %w", p, err)
		}
	}
	return nil
}

// writeNew writes a file that must not exist yet, so a referenced file
// never replaces the staged compose.yaml, .env or override.
func writeNew(root *os.Root, name string, b []byte) error {
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}
