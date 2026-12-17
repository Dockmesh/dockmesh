package projectfiles

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func write(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func paths(fs []File) []string {
	var out []string
	for _, f := range fs {
		out = append(out, f.Path)
	}
	return out
}

func TestReadSingleFileVerbatim(t *testing.T) {
	dir := t.TempDir()
	compose := "# my app\nservices:\n  web:\n    image: nginx\n    env_file: stack.env\n"
	write(t, dir, map[string]string{"compose.yaml": compose, ".env": "PW=\"a$b\"\n", "stack.env": "A=1\n"})

	p, err := Read(dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if string(p.Compose) != compose {
		t.Errorf("compose not verbatim: %q", p.Compose)
	}
	if !p.HasEnv || p.Env != nil {
		t.Errorf("without WithEnv: HasEnv %v, Env %v", p.HasEnv, p.Env)
	}
	if got := paths(p.Files); !slices.Equal(got, []string{"stack.env"}) {
		t.Errorf("files %v", got)
	}

	withEnv, err := Read(dir, Options{WithEnv: true})
	if err != nil {
		t.Fatal(err)
	}
	if withEnv.Env == nil || string(withEnv.Env.Content) != "PW=\"a$b\"\n" {
		t.Fatalf("env %+v", withEnv.Env)
	}
	if p.Sum() == withEnv.Sum() {
		t.Error("the sum does not cover the .env")
	}
	again, err := Read(dir, Options{WithEnv: true})
	if err != nil {
		t.Fatal(err)
	}
	if again.Sum() != withEnv.Sum() {
		t.Error("the sum of the same files differs")
	}
	write(t, dir, map[string]string{"stack.env": "A=2\n"})
	changed, err := Read(dir, Options{WithEnv: true})
	if err != nil {
		t.Fatal(err)
	}
	if changed.Sum() == withEnv.Sum() {
		t.Error("the sum misses a change of a referenced file")
	}
}

func TestReadMergesOverrides(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, map[string]string{
		"compose.yaml":          "services:\n  web:\n    image: nginx:1\n    environment:\n      A: \"1\"\n",
		"compose.override.yaml": "services:\n  web:\n    image: nginx:2\n    environment:\n      B: ${B}\n",
		"compose.prod.yaml":     "services:\n  db:\n    image: postgres\n",
	})
	for _, tt := range []struct {
		name   string
		config []string
		want   []string
		svcs   []string
	}{
		{"default override", nil, []string{"compose.yaml", "compose.override.yaml"}, []string{"db"}},
		{"labels", []string{filepath.Join(dir, "compose.yaml"), filepath.Join(dir, "compose.prod.yaml")}, []string{"compose.yaml", "compose.prod.yaml"}, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p, err := Read(dir, Options{ConfigFiles: tt.config})
			if err != nil {
				t.Fatal(err)
			}
			if got := paths(p.ComposeFiles); !slices.Equal(got, tt.want) {
				t.Errorf("compose files %v, want %v", got, tt.want)
			}
			var doc struct {
				Services map[string]struct {
					Image       string `yaml:"image"`
					Environment any    `yaml:"environment"`
				} `yaml:"services"`
			}
			if err := yaml.Unmarshal(p.Compose, &doc); err != nil {
				t.Fatal(err)
			}
			if tt.config == nil {
				web := doc.Services["web"]
				env, _ := web.Environment.([]any)
				if web.Image != "nginx:2" || !slices.Contains(env, any("A=1")) || !slices.Contains(env, any("B=${B}")) {
					t.Errorf("merged web: %+v", web)
				}
				if _, ok := doc.Services["db"]; ok {
					t.Error("an override the labels don't name was merged")
				}
			} else if _, ok := doc.Services["db"]; !ok {
				t.Errorf("compose.prod.yaml not merged: %s", p.Compose)
			}
		})
	}
}

func TestReadListsWhatItDoesNotRead(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "app")
	write(t, parent, map[string]string{
		"secret.env": "PW=outside\n",
		"app/compose.yaml": `services:
  web:
    image: nginx
    env_file: [../secret.env, /etc/hostname, "${HOME}/x.env", inside.env, link.env, missing.env]
    label_file: labels.txt
`,
		"app/inside.env": "A=1\n",
		"app/labels.txt": "a=b\n",
	})
	if err := os.Symlink(filepath.Join(parent, "secret.env"), filepath.Join(dir, "link.env")); err != nil {
		t.Fatal(err)
	}
	p, err := Read(dir, Options{})
	if err == nil {
		t.Fatalf("a symlink out of the folder was read: %v", paths(p.Files))
	}

	if err := os.Remove(filepath.Join(dir, "link.env")); err != nil {
		t.Fatal(err)
	}
	p, err = Read(dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if got := paths(p.Files); !slices.Equal(got, []string{"inside.env", "labels.txt"}) {
		t.Errorf("files %v", got)
	}
	var skipped []string
	for _, s := range p.Skipped {
		skipped = append(skipped, s.Path)
	}
	for _, want := range []string{"../secret.env", "/etc/hostname", "${HOME}/x.env", "missing.env"} {
		if !slices.Contains(skipped, want) {
			t.Errorf("%s is not listed as skipped: %v", want, p.Skipped)
		}
	}
	for _, f := range p.Files {
		if strings.Contains(string(f.Content), "outside") {
			t.Errorf("read a file outside the folder: %s", f.Path)
		}
	}
}

func TestReadRefusals(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, map[string]string{"compose.yaml": "services: {}\n", "big.yaml": strings.Repeat("#", maxFileSize+1)})
	outside := t.TempDir()
	write(t, outside, map[string]string{"compose.yaml": "services: {}\n", "x.env": "A=1\n"})
	empty := filepath.Join(outside, "none")
	if err := os.Mkdir(empty, 0o755); err != nil {
		t.Fatal(err)
	}

	for _, tt := range []struct {
		name string
		dir  string
		opts Options
		want error
	}{
		{"relative folder", "app", Options{}, ErrUnsafeDir},
		{"system folder", "/etc", Options{}, ErrUnsafeDir},
		{"refused folder", dir, Options{Refused: []string{filepath.Join(dir, "data")}}, ErrUnsafeDir},
		{"inside a refused folder", dir, Options{Refused: []string{filepath.Dir(dir)}}, ErrUnsafeDir},
		{"compose file outside", dir, Options{ConfigFiles: []string{filepath.Join(outside, "compose.yaml")}}, nil},
		{"compose file not YAML", dir, Options{ConfigFiles: []string{filepath.Join(dir, ".env")}}, nil},
		{"too large", dir, Options{ConfigFiles: []string{"big.yaml"}}, nil},
		{"no compose file", empty, Options{}, ErrNoComposeFile},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Read(tt.dir, tt.opts)
			if err == nil {
				t.Fatal("read")
			}
			if tt.want != nil && !errors.Is(err, tt.want) {
				t.Errorf("err %v, want %v", err, tt.want)
			}
		})
	}

	p, err := Read(dir, Options{EnvFile: filepath.Join(outside, "x.env"), WithEnv: true})
	if err != nil {
		t.Fatal(err)
	}
	if p.Env != nil || len(p.Skipped) != 1 {
		t.Errorf("an env file outside the folder: env %v, skipped %v", p.Env, p.Skipped)
	}
	write(t, dir, map[string]string{"id_rsa": "KEY\n"})
	p, err = Read(dir, Options{EnvFile: filepath.Join(dir, "id_rsa"), WithEnv: true})
	if err != nil {
		t.Fatal(err)
	}
	if p.Env != nil {
		t.Error("an env file not named .env was read")
	}
}

// A project must not bring files Dockmesh manages in the stack folder, and
// an override merge refuses aliases that the merged output would repeat.
func TestReadKeepsManagedFilesOut(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, map[string]string{
		"compose.yaml": `services:
  web:
    image: nginx
    env_file: [.env.age, ok.env]
    label_file: .dockmesh.meta.json
    extends: {file: compose.yaml, service: web}
`,
		"compose.override.yaml": "services: {}\n",
		".env.age":              "x\n", ".dockmesh.meta.json": "{}\n", "ok.env": "A=1\n",
	})
	p, err := Read(dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if got := paths(p.Files); !slices.Equal(got, []string{"ok.env"}) {
		t.Errorf("files %v", got)
	}
	var skipped []string
	for _, s := range p.Skipped {
		skipped = append(skipped, s.Path)
	}
	slices.Sort(skipped)
	if !slices.Equal(skipped, []string{".dockmesh.meta.json", ".env.age"}) {
		t.Errorf("skipped %v", p.Skipped)
	}
	if err := WriteFiles(t.TempDir(), []File{{Path: ".env.age", Content: []byte("x")}}); !errors.Is(err, ErrUnsafePath) {
		t.Errorf("WriteFiles of a managed file: %v", err)
	}

	// Anchors work in a merge; aliases that would blow the merged file up
	// past the read limit are refused.
	write(t, dir, map[string]string{"compose.override.yaml": "x-common: &c\n  restart: always\nservices:\n  web:\n    <<: *c\n"})
	p, err = Read(dir, Options{})
	if err != nil {
		t.Fatalf("anchor in a merged override: %v", err)
	}
	if !strings.Contains(string(p.Compose), "restart: always") {
		t.Errorf("anchor not resolved: %s", p.Compose)
	}
	big := strings.Repeat("y", 3<<20)
	write(t, dir, map[string]string{"compose.override.yaml": "x: &a \"" + big + "\"\nx2: &b [*a, *a, *a, *a, *a, *a, *a, *a, *a, *a]\nx3: [*b, *b]\nservices: {}\n"})
	if _, err := Read(dir, Options{}); err == nil || !strings.Contains(err.Error(), errTooLarge.Error()) {
		t.Errorf("an alias bomb in a merged override: %v", err)
	}
}
