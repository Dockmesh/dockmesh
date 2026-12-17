package compose

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
)

// ReferencedFiles lists the files besides compose.yaml, the override and
// the stack's .env that a deploy of the stack in stackDir reads: include
// and extends targets, env_file and label_file entries, and the .env of
// an included project. Paths are relative to stackDir, with forward
// slashes. Every one of them was checked to be a regular file inside the
// folder; a path outside it fails the load.
func ReferencedFiles(ctx context.Context, stackDir, stackName, envContent, overrideName string) ([]string, error) {
	files, err := openStackFiles(stackDir)
	if err != nil {
		return nil, err
	}
	defer files.Close()
	composeFiles := composeFiles(files.dir, overrideName)
	proj, err := loadUnresolved(ctx, files, composeFiles, stackName, envContent, false)
	if err != nil {
		return nil, err
	}
	if err := checkProjectFileRefs(files, proj, true); err != nil {
		return nil, err
	}
	own := map[string]bool{".env": true}
	for _, f := range composeFiles {
		own[filepath.Base(f)] = true
	}
	var out []string
	for _, f := range slices.Sorted(maps.Keys(files.used)) {
		if !own[f] {
			out = append(out, f)
		}
	}
	return out, nil
}

type stackFilesCtxKey struct{}

// WithStackFiles hands a deploy the content of the files ReferencedFiles
// listed, as read once when the deploy checked the stack.
func WithStackFiles(ctx context.Context, files map[string][]byte) context.Context {
	if len(files) == 0 {
		return ctx
	}
	return context.WithValue(ctx, stackFilesCtxKey{}, files)
}

// StackFilesOf returns the files set with WithStackFiles.
func StackFilesOf(ctx context.Context) map[string][]byte {
	files, _ := ctx.Value(stackFilesCtxKey{}).(map[string][]byte)
	return files
}

// StageStackFiles writes the files of ctx into a staging directory, so the
// load of the staged compose file finds them where the stack folder has
// them. Paths come from ReferencedFiles; the os.Root refuses any that
// would leave dir.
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
		if err := root.WriteFile(filepath.FromSlash(p), files[p], 0o600); err != nil {
			return fmt.Errorf("stage %s: %w", p, err)
		}
	}
	return nil
}
