package compose

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/dockmesh/dockmesh/internal/stacks"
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

func contentOf(files map[string]stacks.EnvFile) map[string][]byte {
	out := map[string][]byte{}
	for p, f := range files {
		out[p] = f.Content
	}
	return out
}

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
	got, _, err := ReferencedFiles(context.Background(), dir, "refs", "OWN=1\n", "", []byte(referencing), nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"base.yaml", "db.env", "labels.txt", "sub/.env", "sub/inc.yaml"}; !slices.Equal(slices.Sorted(maps.Keys(got)), want) {
		t.Errorf("ReferencedFiles = %q, want %q", slices.Sorted(maps.Keys(got)), want)
	}
	if string(got["db.env"].Content) != "DB=pw\n" {
		t.Errorf("db.env = %q", got["db.env"].Content)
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
			if _, _, err := ReferencedFiles(context.Background(), dir, "refs", "", "", []byte(tt.compose), nil); !errors.Is(err, ErrComposeFileRef) {
				t.Errorf("err = %v, want a refusal", err)
			}
		})
	}
}

// A staging copy with the referenced files loads like the stack folder.
func TestStagedStackFilesLoad(t *testing.T) {
	dir := referencingStack(t)
	files, _, err := ReferencedFiles(context.Background(), dir, "refs", "OWN=1\n", "", []byte(referencing), nil)
	if err != nil {
		t.Fatal(err)
	}
	staged := t.TempDir()
	writeTree(t, staged, map[string]string{"compose.yaml": referencing})
	if _, err := LoadProject(context.Background(), staged, "refs", "OWN=1\n"); !errors.Is(err, ErrComposeFileRef) {
		t.Fatalf("a staging copy without the files loaded: %v", err)
	}
	ctx := WithStackFiles(context.Background(), contentOf(files))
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

// A special file in place of a referenced one is refused, without the load
// blocking on it.
func TestReferencedFilesRefusesFIFO(t *testing.T) {
	dir := t.TempDir()
	compose := "services:\n  app:\n    image: busybox\n    env_file: db.env\n"
	writeTree(t, dir, map[string]string{"compose.yaml": compose})
	if err := syscall.Mkfifo(filepath.Join(dir, "db.env"), 0o600); err != nil {
		t.Skip(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, _, err := ReferencedFiles(ctx, dir, "refs", "", "", []byte(compose), nil); !errors.Is(err, ErrComposeFileRef) {
		t.Errorf("err = %v, want a refusal", err)
	}
}

// The listing reads the compose bytes it is given, not compose.yaml on
// disk, and follows the override.
func TestReferencedFilesOfOverride(t *testing.T) {
	dir := t.TempDir()
	writeTree(t, dir, map[string]string{
		"compose.yaml": "services:\n  app:\n    image: busybox\n    env_file: disk.env\n",
		"base.yaml":    "services:\n  base:\n    image: busybox\n",
		"disk.env":     "X=1\n",
	})
	overlay := []byte("services:\n  app:\n    extends: {file: base.yaml, service: base}\n")
	got, _, err := ReferencedFiles(context.Background(), dir, "refs", "", "prod", []byte("services:\n  app:\n    image: busybox\n"), overlay)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"base.yaml"}; !slices.Equal(slices.Sorted(maps.Keys(got)), want) {
		t.Errorf("ReferencedFiles = %q, want %q", slices.Sorted(maps.Keys(got)), want)
	}
}

// The .env of an included project is read, listed and staged like the other
// files.
func TestReferencedFilesIncludeEnv(t *testing.T) {
	dir := t.TempDir()
	compose := "include: [sub/inc.yaml]\n"
	writeTree(t, dir, map[string]string{
		"compose.yaml": compose,
		"sub/inc.yaml": "services:\n  app:\n    image: busybox:${TAG:-latest}\n",
		"sub/.env":     "TAG=pinned\n",
	})
	files, _, err := ReferencedFiles(context.Background(), dir, "refs", "", "", []byte(compose), nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"sub/.env", "sub/inc.yaml"}; !slices.Equal(slices.Sorted(maps.Keys(files)), want) {
		t.Fatalf("ReferencedFiles = %q, want %q", slices.Sorted(maps.Keys(files)), want)
	}
	staged := t.TempDir()
	writeTree(t, staged, map[string]string{"compose.yaml": compose})
	ctx := WithStackFiles(context.Background(), contentOf(files))
	if err := StageStackFiles(ctx, staged); err != nil {
		t.Fatal(err)
	}
	proj, err := LoadProject(ctx, staged, "refs", "")
	if err != nil {
		t.Fatal(err)
	}
	if img := proj.Services["app"].Image; img != "busybox:pinned" {
		t.Errorf("image = %s, want the included project's .env applied", img)
	}
}

func TestReferencedFilesRefusesEscapingIncludeEnv(t *testing.T) {
	outside := t.TempDir()
	writeTree(t, outside, map[string]string{"secret.env": "TAG=x\n"})
	dir := t.TempDir()
	compose := "include: [sub/inc.yaml]\n"
	writeTree(t, dir, map[string]string{"compose.yaml": compose, "sub/inc.yaml": "services:\n  app:\n    image: busybox\n"})
	if err := os.Symlink(filepath.Join(outside, "secret.env"), filepath.Join(dir, "sub", ".env")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ReferencedFiles(context.Background(), dir, "refs", "", "", []byte(compose), nil); !errors.Is(err, ErrComposeFileRef) {
		t.Errorf("err = %v, want a refusal", err)
	}
}

// The .env of an included project is optional too, so its absence is
// listed like that of an optional env_file.
func TestReferencedFilesMissingIncludeEnv(t *testing.T) {
	const main = "include: [sub/inc.yaml]\n"
	dir := t.TempDir()
	writeTree(t, dir, map[string]string{"compose.yaml": main, "sub/inc.yaml": "services:\n  side:\n    image: busybox\n"})
	got, _, err := ReferencedFiles(t.Context(), dir, "refs", "", "", []byte(main), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !got["sub/.env"].Missing {
		t.Errorf("sub/.env = %+v, want missing", got["sub/.env"])
	}
	writeTree(t, dir, map[string]string{"sub/.env": "A=1\n"})
	if got, _, err = ReferencedFiles(t.Context(), dir, "refs", "", "", []byte(main), nil); err != nil || string(got["sub/.env"].Content) != "A=1\n" {
		t.Errorf("sub/.env = %+v, %v", got["sub/.env"], err)
	}
}

func TestReferencedFilesLimitAppliesToOptional(t *testing.T) {
	yaml := "services:\n  app:\n    image: busybox\n    env_file:\n"
	for i := range maxComposeFiles + 1 {
		yaml += "      - {path: e" + strconv.Itoa(i) + ", required: false}\n"
	}
	dir := t.TempDir()
	for i := range maxComposeFiles + 1 {
		writeTree(t, dir, map[string]string{"e" + strconv.Itoa(i): "A=1\n"})
	}
	if _, _, err := ReferencedFiles(t.Context(), dir, "refs", "", "", []byte(yaml), nil); !errors.Is(err, ErrFileLimit) || !errors.Is(err, ErrComposeFileRef) {
		t.Errorf("err = %v, want ErrFileLimit", err)
	}
}
