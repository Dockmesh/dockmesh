package handlers

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path"
	"path/filepath"

	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/stacks"
	"github.com/dockmesh/dockmesh/internal/swarmconvert"
)

// envFileInvalid names no file or line: the parser's error quotes them.
var envFileInvalid = swarmconvert.Finding{
	Key: "env_file", Code: "swarm_env_file_invalid",
	Message: "An env_file has a line that can't be parsed. Every line must be KEY=VALUE.",
}

// swarmSnapshot is a stack's snapshot with the files its env_file entries
// name. A compose file that doesn't load has none; buildSwarm reports why.
func (h *Handlers) swarmSnapshot(ctx context.Context, name string) (*stacks.Snapshot, error) {
	snap, err := h.Stacks.Snapshot(name)
	if err != nil {
		return nil, err
	}
	staged, envContent, cleanup, err := h.stageSwarm(ctx, snap, snap.ActiveOverride)
	if err != nil {
		slog.Info("swarm: stage stack for env files", "stack", name, "err", err)
		return snap, nil
	}
	defer cleanup()
	refs, err := compose.EnvFileRefs(ctx, staged, name, envContent, snap.ActiveOverride)
	if err != nil {
		slog.Info("swarm: read env_file entries", "stack", name, "err", err)
		return snap, nil
	}
	var paths []string
	for _, ref := range refs {
		if !ref.Outside && !stagedFile(staged, ref.Path) {
			paths = append(paths, ref.Path)
		}
	}
	dir, err := h.Stacks.Dir(name)
	if err != nil {
		return nil, err
	}
	files, err := compose.ReadStackFiles(dir, paths)
	if err != nil {
		return nil, err
	}
	return snap, h.Stacks.AddEnvFiles(snap, files)
}

// checkSwarmStack is checkStack with the stack's env files included.
func (h *Handlers) checkSwarmStack(w http.ResponseWriter, r *http.Request, name string) (*stacks.Snapshot, bool) {
	snap, err := h.swarmSnapshot(r.Context(), name)
	if err != nil {
		writeStackError(w, err)
		return nil, false
	}
	return snap, h.checkChanged(w, r, snap)
}

// stageSwarm writes the compose files of snap and, as .env, the
// environment its variables resolve with to a staging directory. The
// environment is returned as well.
func (h *Handlers) stageSwarm(ctx context.Context, snap *stacks.Snapshot, env string) (string, string, func(), error) {
	envContent, err := h.mergeGlobalEnv(ctx, snap.Detail.Env)
	if err != nil {
		return "", "", nil, err
	}
	staged, cleanup, err := compose.NewStagingDir("", "dockmesh-swarm-"+snap.Name+"-")
	if err != nil {
		return "", "", nil, err
	}
	files := map[string][]byte{"compose.yaml": []byte(snap.Detail.Compose)}
	if env != "" && snap.OverrideFile != nil {
		files["compose."+env+".yaml"] = snap.OverrideFile
	}
	if envContent != "" {
		files[".env"] = []byte(envContent)
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(staged, name), content, 0o600); err != nil {
			cleanup()
			return "", "", nil, err
		}
	}
	return staged, envContent, cleanup, nil
}

func stagedFile(staged, name string) bool {
	_, err := os.Lstat(filepath.Join(staged, filepath.FromSlash(name)))
	return err == nil
}

// stageEnvFiles writes the env files of snap that the staged compose files
// name next to them. Every entry that can't be applied is refused; a
// missing optional file is skipped.
func stageEnvFiles(ctx context.Context, staged string, snap *stacks.Snapshot, envContent, env string) ([]swarmconvert.Finding, error) {
	refs, err := compose.EnvFileRefs(ctx, staged, snap.Name, envContent, env)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(staged)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	var out []swarmconvert.Finding
	for _, ref := range refs {
		refuse := func(code, msg string) {
			out = append(out, swarmconvert.Finding{Service: ref.Service, Key: "env_file " + ref.Path, Code: code, Message: msg})
		}
		if ref.Outside {
			refuse("swarm_env_file_outside", "The env_file is outside the stack folder. Use a relative path inside it.")
			continue
		}
		file, read := snap.EnvFiles[ref.Path]
		present := stagedFile(staged, ref.Path)
		switch {
		case !present && file.Missing:
			if ref.Required {
				refuse("swarm_env_file_missing", "The env_file doesn't exist in the stack folder. Create it or set required: false.")
			}
			continue
		case ref.Format != "" && ref.Format != ".env":
			refuse("swarm_env_file_format", "This env_file format is not supported. Remove format:.")
			continue
		case present:
			continue
		case !read || file.Err != nil:
			refuse("swarm_env_file_unreadable", "The env_file can't be read. It must be a regular file of at most 4 MiB that Dockmesh may read.")
			continue
		}
		if err := root.MkdirAll(path.Dir(ref.Path), 0o700); err != nil {
			return nil, err
		}
		f, err := root.OpenFile(ref.Path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		_, err = f.Write(file.Content)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}
