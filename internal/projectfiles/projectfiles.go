// Package projectfiles reads an existing docker compose project from its
// folder: the compose file, its override files, the .env and the files
// they reference. Every file is read below the project folder through an
// os.Root with size limits; a file outside the folder is listed and not
// read. The server reads the folder named by the compose labels of running
// containers, dmctl and `dockmesh import` read a folder given on the
// command line.
package projectfiles

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/compose-spec/compose-go/v2/override"
	"github.com/dockmesh/dockmesh/internal/safepath"
	"github.com/dockmesh/dockmesh/internal/stackfiles"
	"gopkg.in/yaml.v3"
)

const (
	maxFileSize  = 4 << 20
	maxReadTotal = 32 << 20
	maxFiles     = 128
)

// DefaultComposeNames are the names docker compose looks for, in its order.
var DefaultComposeNames = []string{"compose.yaml", "compose.yml", "docker-compose.yaml", "docker-compose.yml"}

var defaultOverrideNames = []string{"compose.override.yaml", "compose.override.yml", "docker-compose.override.yaml", "docker-compose.override.yml"}

// ErrNoComposeFile means the folder holds none of DefaultComposeNames.
var ErrNoComposeFile = errors.New("no compose file in the project folder")

// ErrUnsafeDir refuses a project folder that can't be a compose project of
// its own: the root directory, or a system directory.
var ErrUnsafeDir = errors.New("the project folder is not one Dockmesh reads from")

// Options says which files of the folder make up the project.
type Options struct {
	// ConfigFiles are the compose files in the order docker compose
	// merged them, absolute or relative to the folder. Empty means the
	// default compose file plus its default override, as docker compose
	// finds them.
	ConfigFiles []string
	// EnvFile is the .env docker compose read; empty means <folder>/.env.
	EnvFile string
	// WithEnv reads the .env. Without it only its presence is reported.
	WithEnv bool
	// Refused are folders that are never read, besides the system ones.
	Refused []string
}

// File is one file read from the folder, by path relative to it with
// forward slashes.
type File struct {
	Path    string `json:"path"`
	Size    int    `json:"size"`
	SHA256  string `json:"sha256"`
	Content []byte `json:"-"`
}

// Skipped is a file the project names but that was not read.
type Skipped struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// Project is what was read from the folder.
type Project struct {
	Dir string
	// Compose is the content of the single compose file, verbatim, or the
	// compose files merged the way docker compose merges them.
	Compose []byte
	// ComposeFiles are the compose files that were read and merged.
	ComposeFiles []File
	// Env is the .env, when Options.WithEnv was set and it exists.
	Env *File
	// HasEnv says whether the .env exists, read or not.
	HasEnv bool
	// Files are the env_file, label_file, include and extends.file
	// targets inside the folder.
	Files []File
	// Skipped lists the files outside the folder and those that could
	// not be read.
	Skipped []Skipped
}

// Sum is a checksum over every file that was read, so a later read can
// prove it got the same files as the one a user reviewed.
func (p *Project) Sum() string {
	h := sha256.New()
	add := func(kind string, f File) {
		fmt.Fprintf(h, "%s\x00%s\x00%s\n", kind, f.Path, f.SHA256)
	}
	for _, f := range p.ComposeFiles {
		add("compose", f)
	}
	if p.Env != nil {
		add("env", *p.Env)
	}
	for _, f := range p.Files {
		add("file", f)
	}
	return hex.EncodeToString(h.Sum(nil))
}

var systemDirs = []string{"/", "/bin", "/boot", "/dev", "/etc", "/lib", "/lib64", "/proc", "/root", "/run", "/sbin", "/sys", "/usr", "/var", "/var/lib", "/var/lib/docker", "/var/run"}

// Read reads the project in dir.
func Read(dir string, opts Options) (*Project, error) {
	if !filepath.IsAbs(dir) {
		return nil, fmt.Errorf("%w: %s is not an absolute path", ErrUnsafeDir, dir)
	}
	resolved, err := filepath.EvalSymlinks(filepath.Clean(dir))
	if err != nil {
		return nil, err
	}
	checked, err := os.Stat(resolved)
	if err != nil {
		return nil, err
	}
	if err := checkDir(resolved, opts.Refused); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(resolved)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	// The folder that was checked must be the one opened, not a symlink
	// swapped in since.
	if opened, err := root.Stat("."); err != nil || !os.SameFile(checked, opened) || !openedAt(root, resolved) {
		return nil, fmt.Errorf("%w: %s changed while it was opened", ErrUnsafeDir, dir)
	}
	r := &reader{root: root, dirs: []string{filepath.Clean(dir), resolved}}
	p := &Project{Dir: resolved}

	names, err := r.composeNames(opts.ConfigFiles, p)
	if err != nil {
		return nil, err
	}
	var merged map[string]any
	for _, name := range names {
		f, err := r.read(name)
		if err != nil {
			return nil, err
		}
		p.ComposeFiles = append(p.ComposeFiles, f)
		if len(names) == 1 {
			p.Compose = f.Content
			break
		}
		var doc map[string]any
		if err := yaml.Unmarshal(f.Content, &doc); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		if merged == nil {
			merged = doc
		} else if merged, err = override.Merge(merged, doc); err != nil {
			return nil, fmt.Errorf("merge %s: %w", name, err)
		}
	}
	if len(names) > 1 {
		// Written out again, an alias repeats its anchor's content, so a
		// small file could grow without bound.
		out := &cappedBuffer{max: maxReadTotal}
		enc := yaml.NewEncoder(out)
		if err := enc.Encode(merged); err != nil {
			return nil, fmt.Errorf("merge the compose files: %w", err)
		}
		if err := enc.Close(); err != nil {
			return nil, fmt.Errorf("merge the compose files: %w", err)
		}
		p.Compose = out.Bytes()
	}

	envName := ".env"
	if opts.EnvFile != "" {
		rel, err := r.rel(opts.EnvFile)
		if err == nil && !strings.HasSuffix(path.Base(rel), ".env") {
			err = errors.New("not named .env or *.env")
		}
		if err != nil {
			p.Skipped = append(p.Skipped, Skipped{Path: opts.EnvFile, Reason: err.Error()})
			envName = ""
		} else {
			envName = rel
		}
	}
	if envName != "" {
		if fi, err := root.Stat(filepath.FromSlash(envName)); err == nil && fi.Mode().IsRegular() {
			p.HasEnv = true
			if opts.WithEnv {
				f, err := r.read(envName)
				if err != nil {
					return nil, err
				}
				f.Path = ".env"
				p.Env = &f
			}
		}
	}

	var doc map[string]any
	if err := yaml.Unmarshal(p.Compose, &doc); err != nil {
		return nil, fmt.Errorf("compose file: %w", err)
	}
	for _, ref := range References(doc) {
		rel, err := r.rel(ref)
		if err != nil {
			p.Skipped = append(p.Skipped, Skipped{Path: ref, Reason: err.Error()})
			continue
		}
		if slices.ContainsFunc(p.Files, func(f File) bool { return f.Path == rel }) ||
			slices.ContainsFunc(p.ComposeFiles, func(f File) bool { return f.Path == rel }) {
			continue
		}
		if stackfiles.Skip(rel) {
			p.Skipped = append(p.Skipped, Skipped{Path: rel, Reason: "Dockmesh keeps this name for its own files (compose.<name>.yaml is an environment override); rename the file in the project"})
			continue
		}
		f, err := r.read(rel)
		if errors.Is(err, fs.ErrNotExist) {
			p.Skipped = append(p.Skipped, Skipped{Path: rel, Reason: "does not exist"})
			continue
		}
		if err != nil {
			return nil, err
		}
		p.Files = append(p.Files, f)
	}
	slices.SortFunc(p.Files, func(a, b File) int { return strings.Compare(a.Path, b.Path) })
	return p, nil
}

// openedAt reports whether the kernel's path of the opened root is want,
// which closes a swap between resolving and checking the path. Without
// /proc it trusts the os.SameFile check.
func openedAt(root *os.Root, want string) bool {
	f, err := root.Open(".")
	if err != nil {
		return false
	}
	defer f.Close()
	got, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", f.Fd()))
	if err != nil {
		return true
	}
	return got == want
}

var errTooLarge = fmt.Errorf("the merged compose file is larger than %d MiB", maxReadTotal>>20)

// cappedBuffer refuses writes past max.
type cappedBuffer struct {
	bytes.Buffer
	max int
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if b.Len()+len(p) > b.max {
		return 0, errTooLarge
	}
	return b.Buffer.Write(p)
}

func checkDir(dir string, refused []string) error {
	fi, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	if filepath.Separator == '/' && slices.Contains(systemDirs, dir) {
		return fmt.Errorf("%w: %s", ErrUnsafeDir, dir)
	}
	for _, r := range refused {
		if r == "" {
			continue
		}
		if rr, err := filepath.EvalSymlinks(r); err == nil {
			r = rr
		}
		if within(dir, r) || within(r, dir) {
			return fmt.Errorf("%w: %s", ErrUnsafeDir, dir)
		}
	}
	return nil
}

// within reports whether p is base or below it.
func within(p, base string) bool {
	rel, err := filepath.Rel(base, p)
	return err == nil && (rel == "." || filepath.IsLocal(rel))
}

type reader struct {
	root  *os.Root
	dirs  []string
	total int64
	files int
}

// rel turns a path the project names into one relative to the folder. A
// path that leaves the folder, or one with ${...} that only compose could
// resolve, is refused.
func (r *reader) rel(p string) (string, error) {
	if strings.Contains(p, "$") {
		return "", errors.New("the path uses a variable")
	}
	if strings.HasPrefix(p, "~") {
		return "", errors.New("outside the project folder")
	}
	native := filepath.FromSlash(p)
	if filepath.IsAbs(native) {
		for _, d := range r.dirs {
			if rel, err := filepath.Rel(d, filepath.Clean(native)); err == nil && filepath.IsLocal(rel) {
				return filepath.ToSlash(rel), nil
			}
		}
		return "", errors.New("outside the project folder")
	}
	if !filepath.IsLocal(native) {
		return "", errors.New("outside the project folder")
	}
	return filepath.ToSlash(filepath.Clean(native)), nil
}

func (r *reader) composeNames(config []string, p *Project) ([]string, error) {
	if len(config) == 0 {
		var names []string
		for _, n := range DefaultComposeNames {
			if r.isFile(n) {
				names = append(names, n)
				break
			}
		}
		if len(names) == 0 {
			return nil, ErrNoComposeFile
		}
		for _, n := range defaultOverrideNames {
			if r.isFile(n) {
				names = append(names, n)
				break
			}
		}
		return names, nil
	}
	var names []string
	for _, c := range config {
		rel, err := r.rel(c)
		if err == nil && !isYAML(rel) {
			err = errors.New("not a YAML file")
		}
		if err != nil {
			if len(names) == 0 {
				return nil, fmt.Errorf("compose file %s: %w", c, err)
			}
			p.Skipped = append(p.Skipped, Skipped{Path: c, Reason: err.Error()})
			continue
		}
		if !slices.Contains(names, rel) {
			names = append(names, rel)
		}
	}
	return names, nil
}

func isYAML(p string) bool {
	ext := strings.ToLower(path.Ext(p))
	return ext == ".yaml" || ext == ".yml"
}

func (r *reader) isFile(name string) bool {
	fi, err := r.root.Stat(name)
	return err == nil && fi.Mode().IsRegular()
}

// read reads rel through the root: a symlink that leaves the folder, a
// file that isn't regular or one over the limits is refused.
func (r *reader) read(rel string) (File, error) {
	native := filepath.FromSlash(rel)
	fi, err := r.root.Stat(native)
	if err != nil {
		return File{}, fmt.Errorf("%s: %w", rel, err)
	}
	if !fi.Mode().IsRegular() {
		return File{}, fmt.Errorf("%s is not a regular file", rel)
	}
	if fi.Size() > maxFileSize {
		return File{}, fmt.Errorf("%s is larger than %d MiB", rel, maxFileSize>>20)
	}
	f, err := r.root.OpenFile(native, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return File{}, fmt.Errorf("%s: %w", rel, err)
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return File{}, fmt.Errorf("%s is not a regular file", rel)
	}
	b, err := io.ReadAll(io.LimitReader(f, maxFileSize+1))
	if err != nil {
		return File{}, fmt.Errorf("%s: %w", rel, err)
	}
	if len(b) > maxFileSize {
		return File{}, fmt.Errorf("%s is larger than %d MiB", rel, maxFileSize>>20)
	}
	r.files++
	r.total += int64(len(b))
	if r.files > maxFiles || r.total > maxReadTotal {
		return File{}, fmt.Errorf("the project has more than %d files or %d MiB", maxFiles, maxReadTotal>>20)
	}
	sum := sha256.Sum256(b)
	return File{Path: rel, Size: len(b), SHA256: hex.EncodeToString(sum[:]), Content: b}, nil
}

// References lists the env_file, label_file, extends.file and include
// paths of a compose document as written. Included files are not
// followed: their own references are relative to their folder, which a
// deploy checks again.
func References(doc map[string]any) []string {
	var out []string
	addPaths := func(v any) {
		switch t := v.(type) {
		case string:
			out = append(out, t)
		case []any:
			for _, e := range t {
				switch e := e.(type) {
				case string:
					out = append(out, e)
				case map[string]any:
					if s, ok := e["path"].(string); ok {
						out = append(out, s)
					}
				}
			}
		}
	}
	if services, ok := doc["services"].(map[string]any); ok {
		for _, name := range sortedKeys(services) {
			svc, ok := services[name].(map[string]any)
			if !ok {
				continue
			}
			addPaths(svc["env_file"])
			addPaths(svc["label_file"])
			if ext, ok := svc["extends"].(map[string]any); ok {
				if f, ok := ext["file"].(string); ok {
					out = append(out, f)
				}
			}
		}
	}
	if inc, ok := doc["include"].([]any); ok {
		for _, e := range inc {
			switch e := e.(type) {
			case string:
				out = append(out, e)
			case map[string]any:
				addPaths(e["path"])
				addPaths(e["env_file"])
			}
		}
	}
	return out
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// ErrUnsafePath refuses a file to write whose path would leave the folder
// or that Dockmesh manages there itself.
var ErrUnsafePath = errors.New("the path leaves the stack folder or names a file Dockmesh manages")

// WriteFiles writes files below dir, readable by the owner only. A path
// that would leave dir, also through a symlink, is refused.
func WriteFiles(dir string, files []File) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, f := range files {
		p := filepath.FromSlash(f.Path)
		if !filepath.IsLocal(p) || stackfiles.Skip(f.Path) {
			return fmt.Errorf("%w: %s", ErrUnsafePath, f.Path)
		}
		if d := filepath.Dir(p); d != "." {
			if err := root.MkdirAll(d, 0o755); err != nil {
				return err
			}
		}
		if _, err := safepath.WriteFile(root, p, f.Content, 0o600); err != nil {
			return err
		}
	}
	return nil
}
