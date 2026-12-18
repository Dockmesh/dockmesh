package projectfiles

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestWireRoundTrip(t *testing.T) {
	dir := t.TempDir()
	for name, content := range map[string]string{
		"compose.yaml":      "services:\n  web:\n    image: nginx\n    env_file: conf/app.env\n",
		"compose.prod.yaml": "services:\n  web:\n    image: nginx:1\n",
		"conf/app.env":      "A=1\n",
		".env":              "PW=x\n",
	} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	p, err := Read(dir, Options{ConfigFiles: []string{"compose.yaml", "compose.prod.yaml"}, WithEnv: true})
	if err != nil {
		t.Fatal(err)
	}
	w, err := p.ToWire()
	if err != nil {
		t.Fatal(err)
	}
	back, err := w.Project()
	if err != nil {
		t.Fatal(err)
	}
	if back.Sum() != p.Sum() || string(back.Compose) != string(p.Compose) || back.Env == nil || string(back.Env.Content) != "PW=x\n" || len(back.Files) != 1 {
		t.Fatalf("round trip changed the project: %+v", back)
	}
}

// The server takes nothing from an agent's answer on trust: checksums are
// computed from the content, and paths and sizes are checked again.
func TestWireRefuses(t *testing.T) {
	base := func() *Wire {
		return &Wire{Dir: "/srv/p", Compose: []byte("services: {}\n"), ComposeFiles: []WireFile{{Path: "compose.yaml", Content: []byte("services: {}\n")}}}
	}
	tests := []struct {
		name string
		edit func(w *Wire)
		want error
	}{
		{"parent", func(w *Wire) { w.Files = []WireFile{{Path: "../x.env"}} }, ErrUnsafePath},
		{"absolute", func(w *Wire) { w.Files = []WireFile{{Path: "/etc/passwd"}} }, ErrUnsafePath},
		{"not clean", func(w *Wire) { w.Files = []WireFile{{Path: "a/../b.env"}} }, ErrUnsafePath},
		{"name Dockmesh keeps", func(w *Wire) { w.Files = []WireFile{{Path: ".env.age"}} }, ErrUnsafePath},
		{"empty path", func(w *Wire) { w.Env = &WireFile{} }, ErrUnsafePath},
		{"too large", func(w *Wire) {
			for i := range 3 {
				w.Files = append(w.Files, WireFile{Path: "f" + string(rune('a'+i)) + ".env", Content: make([]byte, maxFileSize)})
			}
		}, ErrWireTooLarge},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := base()
			tt.edit(w)
			if _, err := w.Project(); !errors.Is(err, tt.want) {
				t.Fatalf("err %v, want %v", err, tt.want)
			}
		})
	}
	w := base()
	w.ComposeFiles[0].Content = []byte("services: {web: {image: x}}\n")
	p, err := w.Project()
	if err != nil {
		t.Fatal(err)
	}
	w.Skipped = nil
	for i := range 3 * maxFiles {
		w.Skipped = append(w.Skipped, Skipped{Path: "$a", Reason: "uses a variable"}, Skipped{Path: fmt.Sprint(i), Reason: "outside"})
	}
	if p, err := w.Project(); err != nil || len(p.Skipped) != maxFiles+1 || p.Skipped[0].Path != "$a" || p.Skipped[1].Path != "0" {
		t.Fatalf("skipped not capped: %d entries, %v", len(p.Skipped), err)
	}
	sum := sha256.Sum256(w.ComposeFiles[0].Content)
	if f := p.ComposeFiles[0]; f.Size != len(f.Content) || f.SHA256 != hex.EncodeToString(sum[:]) {
		t.Errorf("file %+v", f)
	}
}
