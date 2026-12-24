package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/layout"
	"github.com/dockmesh/dockmesh/internal/linkguard"
	"github.com/dockmesh/dockmesh/internal/safepath"
	"github.com/dockmesh/dockmesh/internal/stackfiles"
	"github.com/dockmesh/dockmesh/internal/stackhelper"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

// The agent runs with docker-group (root-equivalent) rights, so every
// name the server sends is re-validated here with the server's own rules
// before it reaches the filesystem or a bind mount.

// stackDirs are the agent's stacks directories: current takes new stacks,
// earlier ones were current before and may still hold some.
type stackDirs struct {
	current string
	earlier []string
}

// home is the stacks directory that holds stack name: current unless only
// an earlier one has it.
func (d stackDirs) home(name string) string {
	if isDir(filepath.Join(d.current, name)) {
		return d.current
	}
	for _, e := range d.earlier {
		if isDir(filepath.Join(e, name)) {
			return e
		}
	}
	return d.current
}

func (d stackDirs) all() []string { return append([]string{d.current}, d.earlier...) }

// guardOwnPaths names the folders a deploy refuses to mount through a link:
// the agent's and those of a server on the same machine.
func guardOwnPaths(data string, dirs stackDirs) {
	linkguard.Set(linkguard.Paths{
		StackRoots: append(dirs.all(), filepath.Join(data, "stacks")),
		Dirs:       []string{data, defaultDataDir, legacyDataDir, filepath.Dir(agentEnvFile), layout.ConfigDir},
	})
	compose.SetMountLinkRecords(mountedLinks{filepath.Join(data, stackLinksDir)})
}

const stackLinksDir = "stacklinks"

// mountedLinks keeps the links each stack mounted at its last deploy in one
// file per stack, out of reach of the stack's containers.
type mountedLinks struct{ dir string }

func (l mountedLinks) Load(stack string) (map[string]string, bool, error) {
	b, err := os.ReadFile(filepath.Join(l.dir, stack+".json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	links := map[string]string{}
	if err := json.Unmarshal(b, &links); err != nil {
		return nil, false, err
	}
	return links, true, nil
}

func (l mountedLinks) Save(stack string, links map[string]string) error {
	return writeStackJSON(l.dir, stack, links)
}

func isDir(p string) bool {
	fi, err := os.Lstat(p)
	return err == nil && fi.IsDir()
}

// openStacksRoot opens the stacks directory that holds stack name as an
// os.Root, so the per-stack operations below cannot leave it even through
// symlinks.
func openStacksRoot(dirs stackDirs, name string) (*os.Root, error) {
	return openStacksDir(dirs.home(name))
}

func openStacksDir(stacksDir string) (*os.Root, error) {
	dir, err := filepath.Abs(stacksDir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("stacks dir: %w", err)
	}
	return os.OpenRoot(dir)
}

// stacksDirReport lists the current stacks directory and the earlier ones
// that still hold stacks, with their stack counts, for the hello.
func stacksDirReport(dirs stackDirs) []agents.StacksDirInfo {
	var out []agents.StacksDirInfo
	for i, d := range dirs.all() {
		n, err := countStacks(d)
		if err != nil {
			slog.Warn("count stacks", "dir", d, "err", err)
		}
		if i > 0 && n == 0 {
			continue
		}
		out = append(out, agents.StacksDirInfo{Path: d, Current: i == 0, Stacks: n})
	}
	return out
}

// syncStack writes the compose and meta files to the agent's local stacks
// directory so the agent can survive a server loss. The .env file is not
// mirrored: it may hold secrets, and deploys bring their own copy. The
// stack's containers may have the directory mounted; links they put in
// place of the files are replaced and returned.
func syncStack(dirs stackDirs, req agents.StackSyncReq) ([]safepath.Replaced, error) {
	if err := stacks.ValidateName(req.Name); err != nil {
		return nil, err
	}
	stacksRoot, err := openStacksRoot(dirs, req.Name)
	if err != nil {
		return nil, err
	}
	defer stacksRoot.Close()
	if err := stacksRoot.MkdirAll(req.Name, 0o750); err != nil {
		return nil, fmt.Errorf("sync mkdir: %w", err)
	}
	root, err := stacksRoot.OpenRoot(req.Name)
	if err != nil {
		return nil, fmt.Errorf("sync open: %w", err)
	}
	defer root.Close()

	var links []safepath.Replaced
	write := func(name, content string) error {
		link, err := safepath.WriteFile(root, name, []byte(content), 0o640)
		if link != nil {
			slog.Warn("replaced a link in the stack directory with a regular file", "stack", req.Name, "link", link.String())
			links = append(links, *link)
		}
		return err
	}
	if err := write("compose.yaml", req.Compose); err != nil {
		return links, fmt.Errorf("sync compose.yaml: %w", err)
	}
	if req.Meta != "" {
		if err := write(stacks.MetaFileName, req.Meta); err != nil {
			return links, fmt.Errorf("sync meta: %w", err)
		}
	}
	return links, nil
}

// hasMirroredEnv reports whether an older agent left a plaintext .env copy
// in any stack directory.
func hasMirroredEnv(dirs stackDirs) bool {
	var matches []string
	for _, d := range dirs.all() {
		m, err := filepath.Glob(filepath.Join(d, "*", ".env"))
		if err != nil {
			return false
		}
		matches = append(matches, m...)
	}
	for _, m := range matches {
		// A directory here is what Docker creates for a missing bind
		// source, not a copy.
		if fi, err := os.Lstat(m); err == nil && fi.Mode().IsRegular() {
			return true
		}
	}
	return false
}

// removeMirroredEnv deletes the .env copy an older agent left for stack
// name, unless a container of the project bind-mounts it or a directory
// holding it: then someone relies on that file. binds are the bind sources
// of the deployed project and of its containers.
func removeMirroredEnv(dirs stackDirs, name string, binds []string) error {
	if err := stacks.ValidateName(name); err != nil {
		return err
	}
	var errs []error
	for _, d := range dirs.all() {
		if isDir(filepath.Join(d, name)) {
			errs = append(errs, removeMirroredEnvIn(d, name, binds))
		}
	}
	return errors.Join(errs...)
}

func removeMirroredEnvIn(stacksDir, name string, binds []string) error {
	root, err := openStacksDir(stacksDir)
	if err != nil {
		return err
	}
	defer root.Close()
	rel := filepath.Join(name, ".env")
	if _, err := root.Lstat(rel); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	env := filepath.Join(root.Name(), rel)
	// Docker reports the real path of a bind source, which differs from
	// env when the data directory lies behind a symlink.
	realEnv, err := filepath.EvalSymlinks(env)
	if err != nil {
		realEnv = env
	}
	for _, src := range binds {
		cands := []string{filepath.Clean(src)}
		if real, err := filepath.EvalSymlinks(src); err == nil {
			cands = append(cands, real)
		}
		for _, c := range cands {
			for _, e := range []string{env, realEnv} {
				if rel, err := filepath.Rel(c, e); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
					slog.Warn("kept the stack's old .env copy: a container bind-mounts it, and it is no longer updated",
						"stack", name, "bind", src)
					return nil
				}
			}
		}
	}
	return root.Remove(rel)
}

// deleteStack removes the agent's local copy of a stack's files. Bind data
// owned by another user goes through the helper, so an agent that does not
// run as root can delete it too.
func deleteStack(ctx context.Context, files *stackhelper.Helper, dirs stackDirs, name string) error {
	if err := stacks.ValidateName(name); err != nil {
		return err
	}
	var errs []error
	for _, d := range dirs.all() {
		if d != dirs.current && !isDir(filepath.Join(d, name)) {
			continue
		}
		root, err := openStacksDir(d)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		dir := filepath.Join(root.Name(), name)
		_ = root.Close()
		errs = append(errs, files.RemoveAll(ctx, root.Name(), dir))
	}
	return errors.Join(errs...)
}

// stackFilesDir, below the agent's data dir, holds one manifest per stack
// of the files the agent wrote into its stack directory. It stays out of
// the stack directory, which the stack's containers may write.
const stackFilesDir = "stackfiles"

// applyStackFiles writes the files the server sent with a deploy into the
// stack directory of name and records them in manifestDir.
func applyStackFiles(dirs stackDirs, manifestDir, name string, set *stackfiles.Set) (stackfiles.Report, error) {
	if err := stacks.ValidateName(name); err != nil {
		return stackfiles.Report{}, err
	}
	if err := set.Validate(); err != nil {
		return stackfiles.Report{}, err
	}
	root, err := openStacksRoot(dirs, name)
	if err != nil {
		return stackfiles.Report{}, err
	}
	defer root.Close()
	if err := root.MkdirAll(name, 0o750); err != nil {
		return stackfiles.Report{}, err
	}
	stackRoot, err := root.OpenRoot(name)
	if err != nil {
		return stackfiles.Report{}, err
	}
	defer stackRoot.Close()

	prev, err := readStackFilesManifest(manifestDir, name)
	if err != nil {
		return stackfiles.Report{}, err
	}
	next, rep, err := stackfiles.Apply(stackRoot, set, prev)
	if err != nil {
		return rep, err
	}
	if err := writeStackJSON(manifestDir, name, next); err != nil {
		return rep, fmt.Errorf("record stack files: %w", err)
	}
	return rep, nil
}

func readStackFilesManifest(dir, name string) (*stackfiles.Manifest, error) {
	b, err := os.ReadFile(filepath.Join(dir, name+".json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return parseStackFilesManifest(name, b), nil
}

// parseStackFilesManifest returns nil for an unreadable manifest.
func parseStackFilesManifest(name string, b []byte) *stackfiles.Manifest {
	var m stackfiles.Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		slog.Warn("stack files manifest unreadable; treating every file as not written by Dockmesh", "stack", name, "err", err)
		return nil
	}
	return &m
}

// writeStackJSON writes v to the file of stack name in dir.
func writeStackJSON(dir, name string, v any) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, name+".json.tmp-")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(dir, name+".json"))
}

func removeStackJSON(dir, name string) error {
	if err := stacks.ValidateName(name); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(dir, name+".json")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
