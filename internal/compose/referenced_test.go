package compose

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func writeTree(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for p, content := range files {
		full := filepath.Join(dir, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

const referencing = `include:
  - sub/inc.yaml
services:
  app:
    image: busybox
    env_file: [.env, db.env]
    label_file: labels.txt
    extends:
      file: base.yaml
      service: base
`

func referencingStack(t *testing.T) string {
	dir := t.TempDir()
	writeTree(t, dir, map[string]string{
		"compose.yaml": referencing,
		".env":         "OWN=1\n",
		"db.env":       "DB=pw\n",
		"labels.txt":   "team=ops\n",
		"base.yaml":    "services:\n  base:\n    image: busybox\n    environment: {FROM_BASE: \"1\"}\n",
		"sub/inc.yaml": "services:\n  side:\n    image: busybox\n",
	})
	return dir
}

func TestReferencedFiles(t *testing.T) {
	dir := referencingStack(t)
	got, err := ReferencedFiles(context.Background(), dir, "refs", "OWN=1\n", "")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"base.yaml", "db.env", "labels.txt", "sub/inc.yaml"}; !slices.Equal(got, want) {
		t.Errorf("ReferencedFiles = %q, want %q", got, want)
	}
}

func TestReferencedFilesRefusesOutside(t *testing.T) {
	outside := t.TempDir()
	writeTree(t, outside, map[string]string{"secret.env": "X=1\n"})
	tests := []struct {
		name, compose string
		link          bool
	}{
		{"parent directory", "services:\n  app:\n    image: busybox\n    env_file: ../secret.env\n", false},
		{"absolute path", "services:\n  app:\n    image: busybox\n    env_file: " + filepath.Join(outside, "secret.env") + "\n", false},
		{"symlink leaving the folder", "services:\n  app:\n    image: busybox\n    env_file: link.env\n", true},
		{"include outside", "include: [../other.yaml]\nservices:\n  app:\n    image: busybox\n", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			writeTree(t, dir, map[string]string{"compose.yaml": tt.compose})
			if tt.link {
				if err := os.Symlink(filepath.Join(outside, "secret.env"), filepath.Join(dir, "link.env")); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := ReferencedFiles(context.Background(), dir, "refs", "", ""); !errors.Is(err, ErrComposeFileRef) {
				t.Errorf("err = %v, want a refusal", err)
			}
		})
	}
}

// A staging copy with the referenced files loads like the stack folder.
func TestStagedStackFilesLoad(t *testing.T) {
	dir := referencingStack(t)
	refs, err := ReferencedFiles(context.Background(), dir, "refs", "OWN=1\n", "")
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{}
	for _, p := range refs {
		b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(p)))
		if err != nil {
			t.Fatal(err)
		}
		files[p] = b
	}
	staged := t.TempDir()
	writeTree(t, staged, map[string]string{"compose.yaml": referencing})
	if _, err := LoadProject(context.Background(), staged, "refs", "OWN=1\n"); !errors.Is(err, ErrComposeFileRef) {
		t.Fatalf("a staging copy without the files loaded: %v", err)
	}
	ctx := WithStackFiles(context.Background(), files)
	if err := StageStackFiles(ctx, staged); err != nil {
		t.Fatal(err)
	}
	proj, err := LoadProject(ctx, staged, "refs", "OWN=1\n")
	if err != nil {
		t.Fatal(err)
	}
	app := proj.Services["app"]
	if v := app.Environment["DB"]; v == nil || *v != "pw" {
		t.Errorf("env_file db.env: DB = %v", v)
	}
	if v := app.Environment["FROM_BASE"]; v == nil || *v != "1" {
		t.Errorf("extends: FROM_BASE = %v", v)
	}
	if app.Labels["team"] != "ops" {
		t.Errorf("label_file: labels = %v", app.Labels)
	}
	if _, ok := proj.Services["side"]; !ok {
		t.Error("include: service side missing")
	}
}

func TestStageStackFilesRefusesEscape(t *testing.T) {
	for _, p := range []string{"../x.env", "/etc/x.env", "a/../../x.env"} {
		ctx := WithStackFiles(context.Background(), map[string][]byte{p: []byte("X=1\n")})
		if err := StageStackFiles(ctx, t.TempDir()); err == nil {
			t.Errorf("%s was staged", p)
		}
	}
}
