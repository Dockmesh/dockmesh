package handlers

import (
	"context"
	"maps"
	"net/http"
	"os"
	"path"
	"slices"

	"gopkg.in/yaml.v3"

	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/envfile"
	"github.com/dockmesh/dockmesh/internal/stacks"
	"github.com/dockmesh/dockmesh/internal/swarmconvert"
)

// envFileInvalid names no file or line: the parser's error quotes them.
var envFileInvalid = swarmconvert.Finding{
	Key: "env_file", Code: "swarm_env_file_invalid",
	Message: "An env_file has a line that can't be parsed. Every line must be KEY=VALUE.",
}

// swarmSnapshot is a stack's snapshot with the files its env_file entries
// and the file: of its own configs name. A compose file that doesn't load
// has none; buildSwarm reports why.
func (h *Handlers) swarmSnapshot(ctx context.Context, name string) (*stacks.Snapshot, error) {
	snap, err := h.Stacks.Snapshot(name)
	if err != nil {
		return nil, err
	}
	staged, envContent, cleanup, err := h.stageSwarm(ctx, snap, snap.ActiveOverride)
	if err != nil {
		return snap, nil //nolint:nilerr // buildSwarm does the same and reports it
	}
	defer cleanup()
	unresolved, refs, err := compose.LoadForSwarm(ctx, staged, name, envContent, snap.ActiveOverride)
	if err != nil {
		return snap, nil //nolint:nilerr // buildSwarm loads the same files and reports it
	}
	own := ownFiles(snap, envContent, snap.ActiveOverride)
	var paths []string
	for _, ref := range refs {
		if _, ok := own[ref.Path]; !ok && !ref.Outside {
			paths = append(paths, ref.Path)
		}
	}
	for _, f := range stackConfigFiles(unresolved) {
		if !f.Outside {
			paths = append(paths, f.Path)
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

// stageSwarm writes the compose files of snap to a staging directory and
// returns the environment its variables resolve with.
func (h *Handlers) stageSwarm(ctx context.Context, snap *stacks.Snapshot, env string) (staged, envContent string, cleanup func(), err error) {
	envContent, err = h.mergeGlobalEnv(ctx, snap.Detail.Env)
	if err != nil {
		return "", "", nil, err
	}
	staged, cleanup, err = compose.NewStagingDir("", "dockmesh-swarm-"+snap.Name+"-")
	if err != nil {
		return "", "", nil, err
	}
	root, err := os.OpenRoot(staged)
	if err != nil {
		cleanup()
		return "", "", nil, err
	}
	defer root.Close()
	for name, content := range ownFiles(snap, "", env) {
		if err := root.WriteFile(name, content, 0o600); err != nil {
			cleanup()
			return "", "", nil, err
		}
	}
	return staged, envContent, cleanup, nil
}

// ownFiles are the files of a stack an env_file entry takes from the
// snapshot instead of the disk; .env without the global variables.
func ownFiles(snap *stacks.Snapshot, envContent, env string) map[string][]byte {
	out := map[string][]byte{"compose.yaml": []byte(snap.Detail.Compose)}
	if env != "" && snap.OverrideFile != nil {
		out["compose."+env+".yaml"] = snap.OverrideFile
	}
	if own := envfile.StackOnly(envContent); own != "" {
		out[".env"] = []byte(own)
	}
	return out
}

// swarmEnvFiles returns the contents of the env files refs name. Every
// entry that can't be applied is refused; a missing optional file is
// skipped.
func swarmEnvFiles(snap *stacks.Snapshot, refs []compose.EnvFileRef, envContent, env string) (map[string][]byte, []swarmconvert.Finding) {
	own := ownFiles(snap, envContent, env)
	out := map[string][]byte{}
	var refusals []swarmconvert.Finding
	for _, ref := range refs {
		refuse := func(code, msg string) {
			refusals = append(refusals, swarmconvert.Finding{Service: ref.Service, Key: "env_file " + ref.Path, Code: code, Message: msg})
		}
		content, isOwn := own[ref.Path]
		file, read := snap.EnvFiles[ref.Path]
		switch {
		case ref.Outside:
			refuse("swarm_env_file_outside", "The env_file is outside the stack folder. Use a relative path inside it.")
		case !isOwn && file.Missing:
			if ref.Required {
				refuse("swarm_env_file_missing", "The env_file doesn't exist in the stack folder. Create it or set required: false.")
			}
		case ref.Format != "" && ref.Format != ".env" && ref.Format != "raw":
			refuse("swarm_env_file_format", "This env_file format is not supported. Use format: raw or remove format:.")
		case isOwn:
			out[ref.Path] = content
		case !read || file.Err != nil:
			refuse("swarm_env_file_unreadable", "The env_file can't be read. It must be a regular file of at most 4 MiB that Dockmesh may read.")
		default:
			out[ref.Path] = file.Content
		}
	}
	return out, refusals
}

// otherComposeFiles refuses include and extends of files besides the
// stack's own: a Swarm deploy reads those only. A file that doesn't parse
// is left to the load, which reports it.
func otherComposeFiles(own map[string][]byte) []swarmconvert.Finding {
	var out []swarmconvert.Finding
	for _, name := range slices.Sorted(maps.Keys(own)) {
		var doc struct {
			Include  any `yaml:"include"`
			Services map[string]struct {
				Extends any `yaml:"extends"`
			} `yaml:"services"`
		}
		if err := yaml.Unmarshal(own[name], &doc); err != nil {
			continue
		}
		if doc.Include != nil {
			out = append(out, swarmconvert.Finding{Key: "include", Code: "swarm_include",
				Message: "A Swarm deploy doesn't read included files. Move their services into compose.yaml."})
		}
		for _, svc := range slices.Sorted(maps.Keys(doc.Services)) {
			ext, _ := doc.Services[svc].Extends.(map[string]any)
			file, _ := ext["file"].(string)
			if file == "" || own[path.Clean(file)] != nil {
				continue
			}
			out = append(out, swarmconvert.Finding{Service: svc, Key: "extends", Code: "swarm_extends_file",
				Message: "A Swarm deploy doesn't read other files for extends. Move the service it extends into compose.yaml."})
		}
	}
	return out
}
