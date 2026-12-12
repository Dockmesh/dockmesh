package compose

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestValidateEnvironmentName(t *testing.T) {
	good := []string{"", "prod", "staging", "dev-1", "dev_1", "pre-prod"}
	for _, g := range good {
		if err := ValidateEnvironmentName(g); err != nil {
			t.Errorf("ValidateEnvironmentName(%q) rejected: %v", g, err)
		}
	}
	bad := []string{"Prod", "has space", "dot.in.name", "-leading", "_leading", "has/slash"}
	for _, b := range bad {
		if err := ValidateEnvironmentName(b); err == nil {
			t.Errorf("ValidateEnvironmentName(%q) accepted", b)
		}
	}
}

func TestDiscoverEnvironments(t *testing.T) {
	dir := t.TempDir()
	must := func(name, content string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	must("compose.yaml", "services:\n  web:\n    image: nginx:1.25\n")
	must("compose.prod.yaml", "services:\n  web:\n    image: nginx:1.26\n")
	must("compose.staging.yaml", "services:\n  web:\n    image: nginx:1.25-alpine\n")
	must("compose.backup.yml.disabled", "ignore me")
	must("README.md", "ignore me")

	got, err := DiscoverEnvironments(dir)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"prod", "staging"}
	if len(got) != len(want) {
		t.Fatalf("got %v want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v want %v", got, want)
		}
	}
}

func TestMergeEnvironment_BaseOnly(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte("services:\n  web:\n    image: nginx:1.25\n"), 0o644)

	_, merged, err := MergeEnvironment(context.Background(), dir, "app", "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(merged, "nginx:1.25") {
		t.Fatalf("merged missing base image: %s", merged)
	}
}

func TestMergeEnvironment_WithOverride(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "compose.yaml"),
		[]byte("services:\n  web:\n    image: nginx:1.25\n    environment:\n      - TIER=base\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "compose.prod.yaml"),
		[]byte("services:\n  web:\n    image: nginx:1.26\n    environment:\n      - TIER=prod\n"), 0o644)

	_, merged, err := MergeEnvironment(context.Background(), dir, "app", "", "prod", false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(merged, "nginx:1.26") {
		t.Fatalf("override didn't win: %s", merged)
	}
	// compose-go normalises env-list into a map, so the merged yaml
	// renders `TIER: prod` rather than `- TIER=prod`. Either form is
	// fine; we just need the value to come from the override.
	if !strings.Contains(merged, "TIER: prod") && !strings.Contains(merged, "TIER=prod") {
		t.Fatalf("override env didn't win: %s", merged)
	}
}

func TestMergeEnvironment_MissingOverride(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte("services:\n  web:\n    image: nginx:1.25\n"), 0o644)

	_, _, err := MergeEnvironment(context.Background(), dir, "app", "", "prod", false)
	if err == nil {
		t.Fatal("want error for missing override")
	}
	if !strings.Contains(err.Error(), "environment override not found") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestMergeEnvironment_BadName(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte("services:\n  web:\n    image: nginx:1.25\n"), 0o644)

	_, _, err := MergeEnvironment(context.Background(), dir, "app", "", "../../etc/passwd", false)
	if err == nil {
		t.Fatal("want error for bad name")
	}
}

const pathsBase = `services:
  web:
    image: nginx
    volumes:
      - ./html:/html
      - ../shared:/shared
      - /srv/abs:/abs
      - .:/app
    build:
      context: ./src
    configs: [cfg]
    secrets: [key]
configs:
  cfg:
    file: ./cfg.txt
secrets:
  key:
    file: ../keys/key.pem
`

const pathsOverride = "services:\n  web:\n    image: nginx:1.26\n    volumes:\n      - ./prod-data:/data\n"

func TestMergeEnvironmentPaths(t *testing.T) {
	stackDir := filepath.Join(t.TempDir(), "app")
	if err := os.MkdirAll(stackDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{"compose.yaml": pathsBase, "compose.prod.yaml": pathsOverride} {
		if err := os.WriteFile(filepath.Join(stackDir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	parent := filepath.Dir(stackDir)
	merge := map[string]func(keepRelative bool) (string, error){
		"files": func(keepRelative bool) (string, error) {
			_, out, err := MergeEnvironment(context.Background(), stackDir, "app", "", "prod", keepRelative)
			return out, err
		},
		"content": func(keepRelative bool) (string, error) {
			return MergeEnvironmentContent(context.Background(), stackDir, "app", "", "prod", []byte(pathsBase), []byte(pathsOverride), keepRelative)
		},
	}
	tests := []struct {
		name         string
		keepRelative bool
		want         map[string]string
	}{
		{"relative paths stay relative", true, map[string]string{
			"/html": "./html", "/shared": "../shared", "/abs": "/srv/abs", "/app": ".", "/data": "./prod-data",
			"context": "./src", "config": "./cfg.txt", "secret": "../keys/key.pem",
		}},
		{"resolved against the stack directory", false, map[string]string{
			"/html": filepath.Join(stackDir, "html"), "/shared": filepath.Join(parent, "shared"), "/abs": "/srv/abs",
			"/app": stackDir, "/data": filepath.Join(stackDir, "prod-data"), "context": filepath.Join(stackDir, "src"),
			"config": filepath.Join(stackDir, "cfg.txt"), "secret": filepath.Join(parent, "keys", "key.pem"),
		}},
	}
	for _, tt := range tests {
		for via, fn := range merge {
			t.Run(tt.name+"/"+via, func(t *testing.T) {
				out, err := fn(tt.keepRelative)
				if err != nil {
					t.Fatal(err)
				}
				if got := mergedPaths(t, out); !reflect.DeepEqual(got, tt.want) {
					t.Fatalf("paths = %v\nwant    %v\nyaml:\n%s", got, tt.want, out)
				}
			})
		}
	}
}

// mergedPaths reads the bind sources by target and the other file paths
// of service web back from a merged compose file.
func mergedPaths(t *testing.T, merged string) map[string]string {
	t.Helper()
	var doc struct {
		Services map[string]struct {
			Volumes []struct{ Source, Target string }
			Build   struct{ Context string }
		}
		Configs map[string]struct{ File string }
		Secrets map[string]struct{ File string }
	}
	if err := yaml.Unmarshal([]byte(merged), &doc); err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	web := doc.Services["web"]
	for _, v := range web.Volumes {
		out[v.Target] = v.Source
	}
	out["context"] = web.Build.Context
	out["config"] = doc.Configs["cfg"].File
	out["secret"] = doc.Secrets["key"].File
	return out
}

func TestMergeEnvironmentKeepsEnvFileRelative(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"compose.yaml":      "services:\n  web:\n    image: nginx\n    env_file: [web.env]\n",
		"compose.prod.yaml": "services:\n  web:\n    image: nginx:1.26\n",
		"web.env":           "A=1\n",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	_, out, err := MergeEnvironment(context.Background(), dir, "app", "", "prod", true)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "path: web.env") || strings.Contains(out, dir) {
		t.Fatalf("env_file not kept relative:\n%s", out)
	}
}

const ownEnvContent = "FOO=bar\nPW=a$$b\n"

// deployStaged loads a compose file the way a host deploy does: from a
// staging directory with only compose.yaml and .env.
func deployStaged(ctx context.Context, t *testing.T, composeYAML, env string) (map[string]string, error) {
	t.Helper()
	dir, cleanup, err := NewStagingDir(t.TempDir(), "deploy-")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	writeFiles(t, dir, map[string]string{"compose.yaml": composeYAML})
	if env != "" {
		writeFiles(t, dir, map[string]string{".env": env})
	}
	proj, err := LoadProject(ctx, dir, "app", env)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for k, v := range proj.Services["web"].Environment {
		if v != nil {
			out[k] = *v
		}
	}
	return out, nil
}

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// The stack's own environment is normally only on disk as .env.age, so an
// env_file entry for .env must work without that file.
func TestOverrideDeployWithEnvFile(t *testing.T) {
	ctx := context.Background()
	overlay := "services:\n  web:\n    environment:\n      B: c\n"
	own := map[string]string{"FOO": "bar", "PW": "a$b", "B": "c"}
	tests := []struct {
		name, envFile string
		plainOnDisk   bool
		keepRelative  bool
		content       bool // merge from checked bytes, as git deploys do
		want          map[string]string
		wantErr       string
	}{
		{name: "own env encrypted, old agent", envFile: ".env", want: own},
		{name: "own env encrypted", envFile: ".env", keepRelative: true, want: own},
		{name: "own env in plain text, old agent", envFile: ".env", plainOnDisk: true, want: own},
		{name: "own env in plain text", envFile: ".env", plainOnDisk: true, keepRelative: true, want: own},
		{name: "own env, git deploy to an old agent", envFile: ".env", content: true, want: own},
		{name: "own env, git deploy", envFile: ".env", content: true, keepRelative: true, want: own},
		{name: "file in the stack folder, old agent", envFile: "app.env", wantErr: "env_file app.env can't be used here"},
		{name: "both, old agent", envFile: "[.env, app.env]", wantErr: "env_file app.env can't be used here"},
		{name: "optional file, old agent", envFile: "[.env, {path: app.env, required: false}]", want: own},
		{name: "file in the stack folder", envFile: "app.env", keepRelative: true, wantErr: "env_file app.env can't be used here"},
		{name: "file in the stack folder, git deploy", envFile: "app.env", content: true, wantErr: "env_file app.env can't be used here"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			base := "services:\n  web:\n    image: nginx\n    env_file: " + tt.envFile + "\n"
			writeFiles(t, dir, map[string]string{"compose.yaml": base, "compose.prod.yaml": overlay, "app.env": "APP=1\n"})
			if tt.plainOnDisk {
				writeFiles(t, dir, map[string]string{".env": ownEnvContent})
			}
			var merged string
			var err error
			if tt.content {
				merged, err = MergeEnvironmentContent(ctx, dir, "app", ownEnvContent, "prod", []byte(base), []byte(overlay), tt.keepRelative)
			} else {
				_, merged, err = MergeEnvironment(ctx, dir, "app", ownEnvContent, "prod", tt.keepRelative)
			}
			var got map[string]string
			if err == nil {
				got, err = deployStaged(ctx, t, merged, ownEnvContent)
			}
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) || strings.Contains(err.Error(), os.TempDir()) {
					t.Fatalf("err = %v, want %q without a temporary path", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			for k, v := range tt.want {
				if got[k] != v {
					t.Errorf("%s = %q, want %q (all: %v)", k, got[k], v, got)
				}
			}
		})
	}
}

// A migration loads the compose file from the stack folder, where .env is
// usually encrypted.
func TestLoadProjectOwnEnvNotOnDisk(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"compose.yaml": "services:\n  web:\n    image: nginx\n    env_file: .env\n"})
	proj, err := LoadProject(context.Background(), dir, "app", ownEnvContent)
	if err != nil {
		t.Fatal(err)
	}
	if v := proj.Services["web"].Environment["FOO"]; v == nil || *v != "bar" {
		t.Errorf("FOO = %v, want bar", v)
	}
	if _, err := LoadProject(context.Background(), dir, "app", ""); err != nil {
		t.Errorf("empty environment: %v", err)
	}
}

func TestEnvAndLabelFileErrorsHideContent(t *testing.T) {
	for name, env := range map[string]string{
		"odd name":           "A=1\nMIIEhunter2+abc/def\n",
		"unterminated quote": "PW=\"hunter2\n",
	} {
		for _, key := range []string{"env_file: .env", "env_file: x.env", "label_file: x.env"} {
			t.Run(name+" "+key, func(t *testing.T) {
				dir := t.TempDir()
				writeFiles(t, dir, map[string]string{"compose.yaml": svcNginx + "    " + key + "\n", "x.env": env})
				_, err := LoadProject(context.Background(), dir, "app", env)
				if !errors.Is(err, ErrComposeFileRef) || strings.Contains(err.Error(), "hunter2") || strings.Contains(err.Error(), os.TempDir()) {
					t.Fatalf("err = %v, want a refusal without the line or a path", err)
				}
			})
		}
	}
}

func TestStagedMissingFileSaysWhatToDo(t *testing.T) {
	for name, tt := range map[string]struct{ compose, want string }{
		"env_file":         {svcNginx + "    env_file: app.env\n", "use env_file: .env"},
		"label_file":       {svcNginx + "    label_file: l.env\n", "write the labels into compose.yaml"},
		"include":          {"include: [common.yaml]\n" + svcNginx, "write its content into compose.yaml"},
		"include folder":   {"include: [sub/common.yaml]\n" + svcNginx, "write the included content into compose.yaml"},
		"include env_file": {"include: [{path: compose.yaml, env_file: x.env}]\n" + svcNginx, "write the included content into compose.yaml"},
		"extends":          {"services:\n  web:\n    extends: {file: common.yaml, service: web}\n", "write its content into compose.yaml"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := deployStaged(context.Background(), t, tt.compose, ownEnvContent)
			if !errors.Is(err, ErrComposeFileRef) || !strings.Contains(err.Error(), tt.want) || strings.Contains(err.Error(), os.TempDir()) {
				t.Fatalf("err = %v, want %q without a temporary path", err, tt.want)
			}
		})
	}
}

func TestLoadVolumesIgnoresEnvAndLabelFiles(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"compose.yaml":      "services:\n  web:\n    image: nginx\n    env_file: [.env, /srv/app.env]\n    label_file: /srv/labels\n    volumes: [\"data:/d\"]\nvolumes:\n  data:\n    name: ${NAME}\n",
		"compose.prod.yaml": "volumes:\n  cache: {}\n",
	})
	vols, err := LoadVolumes(context.Background(), dir, "app", "NAME=shop\n", "prod")
	if err != nil {
		t.Fatal(err)
	}
	if len(vols) != 2 || vols["data"].Name != "shop" {
		t.Fatalf("volumes = %+v", vols)
	}
	if _, err := LoadVolumes(context.Background(), dir, "app", "", "gone"); !errors.Is(err, ErrEnvironmentNotFound) {
		t.Errorf("missing override: %v", err)
	}
}

// The deploying host interpolates the merged file once more.
func TestMergedValuesKeepDollar(t *testing.T) {
	ctx := context.Background()
	env := "PW=a$hunter2\nOPEN=x${y\n"
	base := svcNginx + "    environment:\n      PW: ${PW}\n      OPEN: ${OPEN}\n      LIT: a$$b\n      K$EY: v\n"
	overlay := "services:\n  web:\n    environment:\n      B: c\n"
	want := map[string]string{"PW": "a$hunter2", "OPEN": "x${y", "LIT": "a$b", "K$EY": "v"}
	for _, keep := range []bool{true, false} {
		dir := t.TempDir()
		writeFiles(t, dir, map[string]string{"compose.yaml": base, "compose.prod.yaml": overlay})
		_, onDisk, err := MergeEnvironment(ctx, dir, "app", env, "prod", keep)
		if err != nil {
			t.Fatal(err)
		}
		fromBytes, err := MergeEnvironmentContent(ctx, dir, "app", env, "prod", []byte(base), []byte(overlay), keep)
		if err != nil {
			t.Fatal(err)
		}
		for _, merged := range []string{onDisk, fromBytes} {
			got, err := deployStaged(ctx, t, merged, env)
			if err != nil {
				t.Fatal(err)
			}
			for k, v := range want {
				if got[k] != v {
					t.Errorf("keepRelative=%v: %s = %q, want %q", keep, k, got[k], v)
				}
			}
		}
	}
}

func TestMergedMultilineValues(t *testing.T) {
	ctx := context.Background()
	for name, script := range map[string]string{
		"plain":               "set -e\necho hi\n",
		"blank first line":    "\nset -e\necho $HOME\n",
		"indented first line": "    indented\nless\n",
		"comment":             "\n#",
		"trailing lines":      "echo\n\n\n",
	} {
		t.Run(name, func(t *testing.T) {
			base, err := json.Marshal(map[string]any{
				"services": map[string]any{"web": map[string]any{
					"image":       "nginx",
					"command":     []string{"sh", "-c", strings.ReplaceAll(script, "$", "$$")},
					"healthcheck": map[string]any{"test": []string{"CMD-SHELL", strings.ReplaceAll(script, "$", "$$")}},
				}},
				"configs": map[string]any{"c": map[string]any{"content": strings.ReplaceAll(script, "$", "$$")}},
			})
			if err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			writeFiles(t, dir, map[string]string{"compose.yaml": string(base), "compose.prod.yaml": "services:\n  web:\n    user: \"1\"\n"})
			_, merged, err := MergeEnvironment(ctx, dir, "app", "", "prod", true)
			if err != nil {
				t.Fatal(err)
			}
			again := t.TempDir()
			writeFiles(t, again, map[string]string{"compose.yaml": merged})
			proj, err := LoadProject(ctx, again, "app", "")
			if err != nil {
				t.Fatalf("%v\n%s", err, merged)
			}
			web := proj.Services["web"]
			if web.Command[2] != script || web.HealthCheck.Test[1] != script || proj.Configs["c"].Content != script {
				t.Errorf("command %q, healthcheck %q, config %q, want %q", web.Command[2], web.HealthCheck.Test[1], proj.Configs["c"].Content, script)
			}
		})
	}
}
