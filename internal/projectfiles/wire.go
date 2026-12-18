package projectfiles

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/dockmesh/dockmesh/internal/stackfiles"
)

// MaxWireBytes bounds the file content one agent answer carries, so it
// fits a single agent frame with its JSON overhead.
const MaxWireBytes = 8 << 20

// WireFile is a File with its content, as an agent sends it.
type WireFile struct {
	Path    string `json:"path"`
	Content []byte `json:"content"`
}

// Wire is a Project as an agent sends it to the server.
type Wire struct {
	Dir          string     `json:"dir"`
	Compose      []byte     `json:"compose"`
	ComposeFiles []WireFile `json:"compose_files"`
	Env          *WireFile  `json:"env,omitempty"`
	HasEnv       bool       `json:"has_env"`
	Files        []WireFile `json:"files"`
	Skipped      []Skipped  `json:"skipped"`
}

// ErrWireTooLarge refuses a project whose files don't fit one answer.
var ErrWireTooLarge = fmt.Errorf("the project files are larger than %d MiB together, too large to read from an agent host", MaxWireBytes>>20)

// ToWire is p as an agent sends it; it refuses one that is too large.
func (p *Project) ToWire() (*Wire, error) {
	total := len(p.Compose)
	conv := func(fs []File) []WireFile {
		out := make([]WireFile, 0, len(fs))
		for _, f := range fs {
			total += len(f.Content)
			out = append(out, WireFile{Path: f.Path, Content: f.Content})
		}
		return out
	}
	w := &Wire{Dir: p.Dir, Compose: p.Compose, ComposeFiles: conv(p.ComposeFiles), HasEnv: p.HasEnv, Files: conv(p.Files), Skipped: capSkipped(p.Skipped)}
	for _, s := range w.Skipped {
		total += 6*len(s.Path) + len(s.Reason)
	}
	if p.Env != nil {
		total += len(p.Env.Content)
		w.Env = &WireFile{Path: p.Env.Path, Content: p.Env.Content}
	}
	if total > MaxWireBytes {
		return nil, ErrWireTooLarge
	}
	return w, nil
}

// capSkipped drops repeated entries and keeps at most maxFiles, so a
// compose file that names one path many times can't blow up the answer.
func capSkipped(in []Skipped) []Skipped {
	seen := map[Skipped]bool{}
	var out []Skipped
	more := 0
	for _, s := range in {
		if seen[s] {
			continue
		}
		seen[s] = true
		if len(out) == maxFiles {
			more++
			continue
		}
		out = append(out, s)
	}
	if more > 0 {
		out = append(out, Skipped{Path: "…", Reason: fmt.Sprintf("%d more not listed", more)})
	}
	return out
}

// Project turns an agent's answer back into a Project. Sizes and checksums
// are computed here from the content, never taken from the agent, and
// paths must stay inside the project folder.
func (w *Wire) Project() (*Project, error) {
	total := len(w.Compose)
	if len(w.ComposeFiles)+len(w.Files) > maxFiles {
		return nil, fmt.Errorf("the project has more than %d files", maxFiles)
	}
	conv := func(wf WireFile) (File, error) {
		if wf.Path == "" || !filepath.IsLocal(filepath.FromSlash(wf.Path)) || filepath.ToSlash(filepath.Clean(filepath.FromSlash(wf.Path))) != wf.Path {
			return File{}, fmt.Errorf("%w: %q", ErrUnsafePath, wf.Path)
		}
		if len(wf.Content) > maxFileSize {
			return File{}, fmt.Errorf("%s is larger than %d MiB", wf.Path, maxFileSize>>20)
		}
		total += len(wf.Content)
		sum := sha256.Sum256(wf.Content)
		return File{Path: wf.Path, Size: len(wf.Content), SHA256: hex.EncodeToString(sum[:]), Content: wf.Content}, nil
	}
	p := &Project{Dir: w.Dir, Compose: w.Compose, HasEnv: w.HasEnv || w.Env != nil, Skipped: capSkipped(w.Skipped)}
	for _, wf := range w.ComposeFiles {
		f, err := conv(wf)
		if err != nil {
			return nil, err
		}
		p.ComposeFiles = append(p.ComposeFiles, f)
	}
	for _, wf := range w.Files {
		f, err := conv(wf)
		if err != nil {
			return nil, err
		}
		if stackfiles.Skip(f.Path) {
			return nil, fmt.Errorf("%w: %s", ErrUnsafePath, f.Path)
		}
		p.Files = append(p.Files, f)
	}
	if w.Env != nil {
		f, err := conv(*w.Env)
		if err != nil {
			return nil, err
		}
		p.Env = &f
	}
	if total > MaxWireBytes {
		return nil, ErrWireTooLarge
	}
	if len(p.ComposeFiles) == 0 || len(p.Compose) == 0 {
		return nil, errors.New("the agent sent no compose file")
	}
	return p, nil
}
