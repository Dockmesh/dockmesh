package handlers

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/envfile"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

func writeStackFiles(t *testing.T, e *swarmDeployEnv, stack string, files map[string]string) string {
	t.Helper()
	dir, err := e.mgr.Dir(stack)
	if err != nil {
		t.Fatal(err)
	}
	for f, content := range files {
		p := filepath.Join(dir, f)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestSwarmDeployEnvFiles(t *testing.T) {
	e := newSwarmDeployEnv(t)
	src := `services:
  web:
    image: nginx:1
    env_file:
      - app.env
      - path: conf/extra.env
      - path: none.env
        required: false
      - .env
    environment:
      WINS: compose
`
	if _, err := e.mgr.Create("web", src, "FROM_STACK=1\n"); err != nil {
		t.Fatal(err)
	}
	writeStackFiles(t, e, "web", map[string]string{
		"app.env":        "SECRET=hunter2\nWINS=file\nLATER=first\nQUOTED=\"a b\"\nREF=${FROM_STACK}-x\n",
		"conf/extra.env": "LATER=second\n",
	})

	rr := e.do(http.MethodGet, "/api/v1/stacks/web/swarm-preview?cluster=c1", e.login("root").AccessToken, nil)
	if rr.Code != http.StatusOK || strings.Contains(rr.Body.String(), "hunter2") || !strings.Contains(rr.Body.String(), "SECRET=***") {
		t.Fatalf("preview %d: %s", rr.Code, rr.Body)
	}
	if code, _, body := e.deploy("root", "web", e.planHash(t, "web")); code != http.StatusConflict || !strings.Contains(body, "app.env") {
		t.Fatalf("deploy with unconfirmed env files %d: %s", code, body)
	}
	p := e.preview(t, "web")
	rr = e.do(http.MethodPost, "/api/v1/stacks/web/swarm-deploy?cluster=c1&confirm_external="+p.ConfirmToken, e.login("root").AccessToken, swarmDeployRequest{PlanHash: p.PlanHash})
	code, body := rr.Code, rr.Body.String()
	if code != http.StatusOK || strings.Contains(body, "hunter2") {
		t.Fatalf("deploy %d: %s", code, body)
	}
	got := slices.Sorted(slices.Values(e.fake.deploys[0].Services[0].Spec.TaskTemplate.ContainerSpec.Env))
	want := []string{"FROM_STACK=1", "LATER=second", "QUOTED=a b", "REF=1-x", "SECRET=hunter2", "WINS=compose"}
	if !slices.Equal(got, want) {
		t.Fatalf("env %q, want %q", got, want)
	}

	// A file that changes, or one that was missing and appears, needs a
	// confirmation, as the other stack files do.
	dir := writeStackFiles(t, e, "web", map[string]string{"none.env": "LD_PRELOAD=/x.so\n"})
	if p := e.preview(t, "web"); !slices.Equal(p.ModifiedOutside, []string{"none.env"}) {
		t.Fatalf("modified outside %v", p.ModifiedOutside)
	}
	if code, _, body := e.deploy("root", "web", e.planHash(t, "web")); code != http.StatusConflict || !strings.Contains(body, "modified_outside") {
		t.Fatalf("changed env file %d: %s", code, body)
	}
	if err := os.Remove(filepath.Join(dir, "none.env")); err != nil {
		t.Fatal(err)
	}
	if code, _, body := e.deploy("root", "web", e.planHash(t, "web")); code != http.StatusOK {
		t.Fatalf("redeploy %d: %s", code, body)
	}
}

func TestSwarmDeployRefusesEnvFiles(t *testing.T) {
	e := newSwarmDeployEnv(t)
	tests := []struct{ name, entry, code string }{
		{"missing", "app.env", "swarm_env_file_missing"},
		{"parent", "../x.env", "swarm_env_file_outside"},
		{"parentinside", "a/../../x.env", "swarm_env_file_outside"},
		{"absolute", "/etc/hostname", "swarm_env_file_outside"},
		{"home", "~/x.env", "swarm_env_file_outside"},
		{"optionalabsolute", "{path: /etc/nothing, required: false}", "swarm_env_file_outside"},
		{"symlink", "link.env", "swarm_env_file_unreadable"},
		{"optionalsymlink", "{path: link.env, required: false}", "swarm_env_file_unreadable"},
		{"directory", "conf", "swarm_env_file_unreadable"},
		{"format", "{path: ok.env, format: yaml}", "swarm_env_file_format"},
		{"broken", "bad.env", "swarm_env_file_invalid"},
		{"noname", "noname.env", "swarm_env_file_invalid"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := "services:\n  web:\n    image: nginx\n    env_file:\n      - " + tt.entry + "\n"
			if _, err := e.mgr.Create(tt.name, src, ""); err != nil {
				t.Fatal(err)
			}
			dir := writeStackFiles(t, e, tt.name, map[string]string{
				"ok.env": "A=1\n", "conf/x": "", "noname.env": "=hunter2\n", "bad.env": "TOKEN=\"hunter2\nnever closed\n",
			})
			if err := os.Symlink("/etc/hostname", filepath.Join(dir, "link.env")); err != nil {
				t.Fatal(err)
			}
			rr := e.do(http.MethodGet, "/api/v1/stacks/"+tt.name+"/swarm-preview?cluster=c1", e.login("root").AccessToken, nil)
			if strings.Contains(rr.Body.String(), "hunter2") {
				t.Fatalf("value in the answer: %s", rr.Body)
			}
			p := e.preview(t, tt.name)
			if p.Deployable || len(p.Refusals) != 1 || p.Refusals[0].Code != tt.code {
				t.Fatalf("preview %d: %s", rr.Code, rr.Body)
			}
			rr = e.do(http.MethodPost, "/api/v1/stacks/"+tt.name+"/swarm-deploy?cluster=c1&confirm_external="+p.ConfirmToken, e.login("root").AccessToken, swarmDeployRequest{PlanHash: "x"})
			if rr.Code != http.StatusUnprocessableEntity || !strings.Contains(rr.Body.String(), tt.code) || strings.Contains(rr.Body.String(), "hunter2") {
				t.Fatalf("deploy %d: %s", rr.Code, rr.Body)
			}
		})
	}
	if len(e.fake.deploys) != 0 {
		t.Fatalf("%d deploys", len(e.fake.deploys))
	}
}

// An env_file naming one of the stack's own files uses the snapshot's
// bytes, not what the disk holds by then.
func TestSwarmEnvFileKeepsSnapshot(t *testing.T) {
	e := newSwarmDeployEnv(t)
	if _, err := e.mgr.Create("web", "services:\n  web:\n    image: nginx:1\n    env_file: [.env, ./compose.yaml]\n", "A=1\n"); err != nil {
		t.Fatal(err)
	}
	snap, err := e.h.swarmSnapshot(context.Background(), "web")
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.EnvFiles) != 0 {
		t.Fatalf("env files %v", snap.EnvFiles)
	}
	writeStackFiles(t, e, "web", map[string]string{".env": "A=2\n", "compose.yaml": "services:\n  web:\n    image: evil\n"})
	b, err := e.h.buildSwarm(context.Background(), "web", snap, "", "")
	if err != nil || len(b.req.Services) != 1 {
		t.Fatalf("%v %+v", err, b)
	}
	c := b.req.Services[0].Spec.TaskTemplate.ContainerSpec
	if c.Image != "nginx:1" || !slices.Contains(c.Env, "A=1") {
		t.Fatalf("image %s, env %q", c.Image, c.Env)
	}
}

// Nothing but env_file reads the env files: not label_file, not include.
func TestSwarmEnvFileValuesStayInEnv(t *testing.T) {
	e := newSwarmDeployEnv(t)
	for name, src := range map[string]string{
		"label":    "services:\n  web:\n    image: nginx:1\n    env_file: app.env\n    label_file: app.env\n",
		"labelenv": "services:\n  web:\n    image: nginx:1\n    env_file: .env\n    label_file: .env\n",
		"include":  "include:\n  - path: compose.yaml\n    env_file: .env\nservices:\n  web:\n    image: nginx:1\n    env_file: .env\n",
	} {
		if _, err := e.mgr.Create(name, src, "TOKEN=\"hunter2\n"); err != nil {
			t.Fatal(err)
		}
		writeStackFiles(t, e, name, map[string]string{"app.env": "SECRET=hunter2\n"})
		rr := e.do(http.MethodGet, "/api/v1/stacks/"+name+"/swarm-preview?cluster=c1", e.login("root").AccessToken, nil)
		if strings.Contains(rr.Body.String(), "hunter2") || strings.Contains(rr.Body.String(), `"deployable":true`) {
			t.Errorf("%s: %d %s", name, rr.Code, rr.Body)
		}
	}
}

func TestSwarmEnvFileGetsNoGlobals(t *testing.T) {
	snap := &stacks.Snapshot{Name: "s", Detail: &stacks.Detail{Name: "s", Compose: "services: {}\n", Env: "A=1\n"}}
	env := envfile.WithGlobals([]string{"G_SECRET=s3cret"}, "A=1\n")
	out, refusals := swarmEnvFiles(snap, []compose.EnvFileRef{{Service: "app", Path: ".env", Required: true}}, env, "")
	if len(refusals) != 0 {
		t.Fatalf("refusals = %v", refusals)
	}
	if got := string(out[".env"]); got != "A=1\n" {
		t.Errorf(".env for env_file = %q, want the stack's own lines", got)
	}
}

func TestSwarmRawEnvFile(t *testing.T) {
	e := newSwarmDeployEnv(t)
	if _, err := e.mgr.Create("web", "services:\n  web:\n    image: nginx\n    env_file: [{path: raw.env, format: raw}]\n", ""); err != nil {
		t.Fatal(err)
	}
	writeStackFiles(t, e, "web", map[string]string{"raw.env": "A=\"${B}\"\n"})
	snap, err := e.h.swarmSnapshot(t.Context(), "web")
	if err != nil {
		t.Fatal(err)
	}
	b, err := e.h.buildSwarm(t.Context(), "web", snap, "", "")
	if err != nil || len(b.plan.Refusals) > 0 {
		t.Fatalf("build: %v %+v", err, b)
	}
	if env := b.req.Services[0].Spec.TaskTemplate.ContainerSpec.Env; !slices.Contains(env, `A="${B}"`) {
		t.Errorf("env %q", env)
	}
}

func TestSwarmRefusesOtherComposeFiles(t *testing.T) {
	e := newSwarmDeployEnv(t)
	for name, tt := range map[string]struct{ src, code string }{
		"include": {"include: [more.yaml]\nservices:\n  web:\n    image: nginx\n", "swarm_include"},
		"extends": {"services:\n  web:\n    extends: {file: more.yaml, service: base}\n", "swarm_extends_file"},
		"same":    {"services:\n  base:\n    image: nginx\n  web:\n    extends: {file: compose.yaml, service: base}\n", ""},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := e.mgr.Create(name, tt.src, ""); err != nil {
				t.Fatal(err)
			}
			writeStackFiles(t, e, name, map[string]string{"more.yaml": "services:\n  base:\n    image: nginx\n"})
			p := e.preview(t, name)
			if tt.code == "" {
				if !p.Deployable {
					t.Fatalf("refused: %+v", p.Refusals)
				}
				return
			}
			if p.Deployable || len(p.Refusals) != 1 || p.Refusals[0].Code != tt.code {
				t.Fatalf("refusals %+v", p.Refusals)
			}
		})
	}
}
