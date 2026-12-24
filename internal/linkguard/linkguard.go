// Package linkguard says where a file reached through a link really lies:
// in Dockmesh's own folders, in the folder of a stack, or anywhere else.
// Containers can have their stack folder mounted and put links in it, and
// Dockmesh reads those files with its own rights.
package linkguard

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
)

// Paths are the places of this process that links are checked against.
type Paths struct {
	// StackRoots hold one folder per stack.
	StackRoots []string
	// Dirs hold Dockmesh's data, configuration and keys. A stack root may
	// lie inside one.
	Dirs []string
	// Files are single files of the same kind outside Dirs. Names that
	// start with one of them, such as a key's backup, count too.
	Files []string
}

var current atomic.Pointer[Paths]

// Set replaces the paths. Empty ones are dropped, relative ones start from
// the working directory.
func Set(p Paths) {
	abs := func(in []string) []string {
		var out []string
		for _, s := range in {
			if s == "" {
				continue
			}
			if a, err := filepath.Abs(s); err == nil && a != string(filepath.Separator) {
				out = append(out, a)
			}
		}
		return out
	}
	current.Store(&Paths{StackRoots: abs(p.StackRoots), Dirs: abs(p.Dirs), Files: abs(p.Files)})
}

// Place is where a file lies.
type Place struct {
	// Own is set for Dockmesh's own files, for the kernel's file systems,
	// which show this process's environment and open files, and for a path
	// that can't be followed.
	Own bool
	// Stack is the stack whose folder holds the file and Rel the path
	// inside it with forward slashes, "." for the folder itself.
	Stack string
	Rel   string
}

var kernelDirs = []string{"/proc", "/sys", "/dev"}

// Locate returns the place of path, which must be free of links, such as
// one from RealPath. roots are stack roots besides those of Set. Folders
// are compared by identity too, so a second mount of the data folder, of a
// stack root or of one stack's folder is recognised.
func Locate(path string, roots ...string) Place {
	if !filepath.IsAbs(path) {
		return Place{Own: true}
	}
	path = filepath.Clean(path)
	for _, d := range kernelDirs {
		if within(d, path) {
			return Place{Own: true}
		}
	}
	p := paths()
	for _, f := range p.Files {
		if strings.HasPrefix(path, f) || strings.HasPrefix(path, resolved(f)) || sameFile(f, path) {
			return Place{Own: true}
		}
	}
	stackRoots := append(append([]string{}, p.StackRoots...), roots...)
	// The nearest folder decides: the stack root lies in the data folder
	// on a default install.
	below := ""
	for dir := path; ; dir = filepath.Dir(dir) {
		if matches(stackRoots, dir) {
			if below == "" {
				return Place{Own: true}
			}
			name, rel, _ := strings.Cut(filepath.ToSlash(below), "/")
			if rel == "" {
				// A file directly in the stack root belongs to no stack.
				if fi, err := os.Lstat(path); err == nil && !fi.IsDir() {
					return Place{}
				}
				rel = "."
			}
			return Place{Stack: name, Rel: rel}
		}
		if matches(p.Dirs, dir) {
			return Place{Own: true}
		}
		if dir == filepath.Dir(dir) {
			return mountedStack(path, stackRoots)
		}
		below = filepath.Join(filepath.Base(dir), below)
	}
}

// mountedStack looks for a stack folder that is mounted a second time
// somewhere above path.
func mountedStack(path string, roots []string) Place {
	type folder struct {
		name string
		info fs.FileInfo
	}
	var folders []folder
	for _, root := range roots {
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			if fi, err := e.Info(); err == nil {
				folders = append(folders, folder{e.Name(), fi})
			}
		}
	}
	rel := "."
	for dir := path; dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		if fi, err := os.Stat(dir); err == nil && fi.IsDir() {
			for _, f := range folders {
				if os.SameFile(fi, f.info) {
					return Place{Stack: f.name, Rel: filepath.ToSlash(rel)}
				}
			}
		}
		rel = filepath.Join(filepath.Base(dir), rel)
	}
	return Place{}
}

// Contains reports whether one of Dockmesh's own places lies below the
// folder path, which must be free of links.
func Contains(path string) bool {
	p := paths()
	for _, list := range [][]string{p.StackRoots, p.Dirs, p.Files} {
		for _, own := range list {
			if within(path, resolved(own)) {
				return true
			}
		}
	}
	return false
}

func paths() Paths {
	if p := current.Load(); p != nil {
		return *p
	}
	return Paths{}
}

func matches(dirs []string, dir string) bool {
	for _, d := range dirs {
		if d == dir || sameFile(d, dir) {
			return true
		}
	}
	return false
}

func sameFile(a, b string) bool {
	fa, err := os.Stat(a)
	if err != nil {
		return false
	}
	fb, err := os.Stat(b)
	return err == nil && os.SameFile(fa, fb)
}

func resolved(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

func within(dir, p string) bool {
	return p == dir || dir == string(filepath.Separator) || strings.HasPrefix(p, dir+string(filepath.Separator))
}

// ErrMoved is returned by RealPath for a file that was removed or replaced
// since it was opened.
var ErrMoved = errors.New("the file was replaced while it was read")

// RealPath is the path of the open file f without links. name is the path
// it was opened by. The answer is about f itself, not about what name
// leads to by now.
func RealPath(f *os.File, name string) (string, error) {
	if p, ok, err := descriptorPath(f); ok || err != nil {
		return p, err
	}
	p, err := filepath.EvalSymlinks(name)
	if errors.Is(err, fs.ErrNotExist) {
		return "", ErrMoved
	}
	if err != nil {
		return "", err
	}
	if p, err = filepath.Abs(p); err != nil {
		return "", err
	}
	open, err := f.Stat()
	if err != nil {
		return "", err
	}
	if now, err := os.Lstat(p); err != nil || !os.SameFile(open, now) {
		return "", ErrMoved
	}
	return p, nil
}
