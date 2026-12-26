package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/moby/moby/api/types/container"

	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

// composeDirHost runs the containers of a compose project started with
// docker compose in dir.
type composeDirHost struct {
	host.Host
	id     string
	labels map[string]string
}

func (p composeDirHost) ID() string   { return p.id }
func (p composeDirHost) Name() string { return p.id }

func (p composeDirHost) ListVolumes(context.Context) ([]any, error) { return nil, nil }

func (p composeDirHost) ListContainers(context.Context, bool) ([]container.Summary, error) {
	return []container.Summary{{ID: "c1", Names: []string{"/shop-web-1"}, State: "running", Labels: p.labels}}, nil
}

func projectLabels(dir string, extra ...string) map[string]string {
	l := map[string]string{
		"com.docker.compose.project":             "shop",
		"com.docker.compose.service":             "web",
		"com.docker.compose.project.working_dir": dir,
		"com.docker.compose.project.config_files": filepath.Join(dir, "compose.yaml") + "," +
			filepath.Join(dir, "compose.override.yaml"),
	}
	for i := 0; i+1 < len(extra); i += 2 {
		l[extra[i]] = extra[i+1]
	}
	return l
}

func newAdoptProjectEnv(t *testing.T, h host.Host) (*authzEnv, *stacks.Manager) {
	t.Helper()
	e := newScopeEnv(t)
	mgr, err := stacks.NewManager(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { mgr.Close() })
	e.h.Stacks = mgr
	e.h.Hosts = host.NewFixedRegistry(h)
	e.router.Group(func(r chi.Router) {
		r.Use(middleware.NewAuth(e.h.Auth))
		r.Use(middleware.RequirePerm(rbac.PermStacksAdopt))
		r.Post("/stacks/adopt", e.h.AdoptStack)
		r.Post("/stacks/adopt/preview", e.h.AdoptPreview)
	})
	return e, mgr
}

func writeProject(t *testing.T, dir string) {
	t.Helper()
	for name, content := range map[string]string{
		"compose.yaml":          "services:\n  web:\n    image: nginx:1\n    env_file: stack.env\n",
		"compose.override.yaml": "services:\n  web:\n    image: nginx:2\n",
		".env":                  "DB_PASSWORD=\"hunter2\"\nPORT=8080\nDATABASE_URL=postgres://app:${DB_PASSWORD}@db/app\n",
		"stack.env":             "A=1\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAdoptPreviewAndAdoptFromProject(t *testing.T) {
	dir := t.TempDir()
	writeProject(t, dir)
	e, mgr := newAdoptProjectEnv(t, composeDirHost{id: "local", labels: projectLabels(dir)})
	e.role("adopter", []rbac.Perm{rbac.PermStacksAdopt}, rbac.Scope{Type: rbac.ScopeHost, Host: "local"})
	e.role("elsewhere", []rbac.Perm{rbac.PermStacksAdopt}, rbac.Scope{Type: rbac.ScopeHost, Host: "agent-9"})
	e.role("viewer-only", []rbac.Perm{rbac.PermStacksView})
	e.user("plain", "adopter")
	e.user("other", "elsewhere")
	e.user("look", "viewer-only")
	plain := e.login("plain").AccessToken

	preview := func(bearer string, withEnv bool) (*adoptPreviewResponse, int, string) {
		rr := e.do(http.MethodPost, "/stacks/adopt/preview", bearer, map[string]any{"name": "shop", "host_id": "local", "with_env": withEnv})
		if rr.Code != http.StatusOK {
			return nil, rr.Code, rr.Body.String()
		}
		var p adoptPreviewResponse
		if err := json.Unmarshal(rr.Body.Bytes(), &p); err != nil {
			t.Fatal(err)
		}
		return &p, rr.Code, rr.Body.String()
	}

	for _, who := range []string{"other", "look"} {
		if _, code, _ := preview(e.login(who).AccessToken, true); code != http.StatusForbidden {
			t.Errorf("%s reads the project files: %d, want 403", who, code)
		}
	}
	p, code, body := preview(plain, false)
	if code != http.StatusOK {
		t.Fatalf("preview: %d %s", code, body)
	}
	if !strings.Contains(p.Compose, "nginx:2") || len(p.ComposeFiles) != 2 || !p.HasEnv || p.Env != nil {
		t.Errorf("preview without .env: %+v", p)
	}
	if len(p.Files) != 1 || p.Files[0].Path != "stack.env" {
		t.Errorf("referenced files %+v", p.Files)
	}

	p, code, body = preview(plain, true)
	if code != http.StatusOK {
		t.Fatalf("preview with .env: %d %s", code, body)
	}
	if strings.Contains(body, "hunter2") {
		t.Error("the preview returns a secret value")
	}
	got := map[string]adoptEnvVar{}
	for _, v := range p.Env {
		got[v.Key] = v
	}
	if !got["DB_PASSWORD"].Secret || !got["DATABASE_URL"].Secret || got["PORT"].Value != "8080" {
		t.Errorf("env preview %+v", p.Env)
	}

	adoptBody := map[string]any{"name": "shop", "host_id": "local", "compose": p.Compose,
		"from_project": map[string]any{"with_env": true, "sum": p.Sum}}
	if err := os.WriteFile(filepath.Join(dir, "stack.env"), []byte("A=changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if rr := e.do(http.MethodPost, "/stacks/adopt", plain, adoptBody); rr.Code != http.StatusConflict {
		t.Fatalf("adopt after a file changed: %d %s", rr.Code, rr.Body)
	}
	if mgr.Has("shop") {
		t.Fatal("stack created although the files changed")
	}
	if err := os.WriteFile(filepath.Join(dir, "stack.env"), []byte("A=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if rr := e.do(http.MethodPost, "/stacks/adopt", plain, adoptBody); rr.Code != http.StatusCreated {
		t.Fatalf("adopt: %d %s", rr.Code, rr.Body)
	}
	d, err := mgr.Get("shop")
	if err != nil {
		t.Fatal(err)
	}
	if d.Env != "DB_PASSWORD=\"hunter2\"\nPORT=8080\nDATABASE_URL=postgres://app:${DB_PASSWORD}@db/app\n" {
		t.Errorf("stack .env %q", d.Env)
	}
	stackDir, _ := mgr.Dir("shop")
	if b, err := os.ReadFile(filepath.Join(stackDir, "stack.env")); err != nil || string(b) != "A=1\n" {
		t.Errorf("stack.env in the stack folder: %q %v", b, err)
	}
}

func TestAdoptPreviewRefusals(t *testing.T) {
	dir := t.TempDir()
	writeProject(t, dir)
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "compose.yaml"), []byte("services: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name string
		host composeDirHost
		want string
	}{
		{"no working dir", composeDirHost{id: "local", labels: map[string]string{"com.docker.compose.project": "shop"}}, "project_dir_unknown"},
		{"system folder", composeDirHost{id: "local", labels: projectLabels("/etc")}, "project_dir_refused"},
		{"missing folder", composeDirHost{id: "local", labels: projectLabels(filepath.Join(dir, "gone"))}, "project_dir_not_visible"},
		{"compose file outside", composeDirHost{id: "local", labels: projectLabels(dir,
			"com.docker.compose.project.config_files", filepath.Join(outside, "compose.yaml"))}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e, _ := newAdoptProjectEnv(t, tt.host)
			e.user("root", "admin")
			root := e.login("root").AccessToken
			rr := e.do(http.MethodPost, "/stacks/adopt/preview", root, map[string]any{"name": "shop", "host_id": "local", "with_env": true})
			if rr.Code != http.StatusUnprocessableEntity {
				t.Fatalf("%d %s", rr.Code, rr.Body)
			}
			if tt.want != "" && !strings.Contains(rr.Body.String(), tt.want) {
				t.Errorf("body %s, want %s", rr.Body, tt.want)
			}
		})
	}
}
