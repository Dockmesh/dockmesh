package handlers

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/migration"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/stacklock"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

type filesHost struct {
	recordingHost
	got    []map[string][]byte
	engine compose.Engine
}

func (f *filesHost) EngineContext(ctx context.Context) context.Context {
	return compose.WithEngine(ctx, f.engine)
}

func (f *filesHost) DeployStack(ctx context.Context, name, _, _ string) (*compose.DeployResult, error) {
	f.record("deploy " + name)
	f.got = append(f.got, compose.StackFilesOf(ctx))
	return &compose.DeployResult{Stack: name}, nil
}

// A deploy asks before it uses an env_file nobody confirmed, or one that
// changed outside Dockmesh, and hands the host the bytes it checked.
func TestDeployConfirmsReferencedFiles(t *testing.T) {
	e := newScopeEnv(t)
	mgr, err := stacks.NewManager(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	mgr.SetSumStore(stacks.NewSumStore(e.db))
	local := &filesHost{recordingHost: recordingHost{id: "local"}}
	e.h.Stacks = mgr
	e.h.Hosts = host.NewFixedRegistry(local)
	e.h.StackLocks = stacklock.New()
	e.h.Audit = audit.NewService(e.db, "")
	e.h.Migrations = migration.NewService(e.db, e.h.Hosts, mgr, e.h.Deployments)
	e.router.Group(func(r chi.Router) {
		r.Use(middleware.NewAuth(e.h.Auth))
		r.With(middleware.RequirePerm(rbac.PermStacksDeploy)).Post("/stacks/{name}/deploy", e.h.DeployStack)
	})
	e.user("root", "admin")
	tok := e.login("root").AccessToken
	if _, err := mgr.Create("app", "services:\n  web:\n    image: x\n    env_file: db.env\n", ""); err != nil {
		t.Fatal(err)
	}
	if err := e.h.Deployments.Set(context.Background(), "app", "local", "deployed"); err != nil {
		t.Fatal(err)
	}
	dir, err := mgr.Dir("app")
	if err != nil {
		t.Fatal(err)
	}
	writeOutside(t, dir, "db.env", "PW=one\n")

	steps := []struct {
		name    string
		confirm bool
		edit    string
		status  int
		want    string
	}{
		{"a new env_file", false, "", http.StatusConflict, ""},
		{"confirmed", true, "", http.StatusOK, "PW=one\n"},
		{"unchanged", false, "", http.StatusOK, "PW=one\n"},
		{"changed by a container", false, "PW=two\n", http.StatusConflict, ""},
		{"confirmed again", true, "", http.StatusOK, "PW=two\n"},
	}
	token := ""
	for _, s := range steps {
		if s.edit != "" {
			writeOutside(t, dir, "db.env", s.edit)
		}
		before := len(local.got)
		path := "/stacks/app/deploy"
		if s.confirm {
			path += "?confirm_external=" + token
		}
		rr := e.do(http.MethodPost, path, tok, nil)
		if rr.Code != s.status {
			t.Fatalf("%s: status %d, want %d: %s", s.name, rr.Code, s.status, rr.Body)
		}
		if s.status != http.StatusOK {
			token = confirmTokenOf(t, rr)
			if len(local.got) != before {
				t.Fatalf("%s: deployed although refused", s.name)
			}
			continue
		}
		if got := string(local.got[len(local.got)-1]["db.env"]); got != s.want {
			t.Errorf("%s: the host got %q, want %q", s.name, got, s.want)
		}
	}
	if calls := local.took(); !slices.Equal(calls, []string{"deploy app", "deploy app", "deploy app"}) {
		t.Errorf("calls = %v", calls)
	}
}

// A file only an override reaches is checked like the others when a deploy
// names that override.
func TestDeployConfirmsFilesOfOverride(t *testing.T) {
	e := newScopeEnv(t)
	mgr, err := stacks.NewManager(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	mgr.SetSumStore(stacks.NewSumStore(e.db))
	local := &filesHost{recordingHost: recordingHost{id: "local"}}
	e.h.Stacks = mgr
	e.h.Hosts = host.NewFixedRegistry(local)
	e.h.StackLocks = stacklock.New()
	e.h.Audit = audit.NewService(e.db, "")
	e.h.Migrations = migration.NewService(e.db, e.h.Hosts, mgr, e.h.Deployments)
	e.router.Group(func(r chi.Router) {
		r.Use(middleware.NewAuth(e.h.Auth))
		r.With(middleware.RequirePerm(rbac.PermStacksDeploy)).Post("/stacks/{name}/deploy", e.h.DeployStack)
	})
	e.user("root", "admin")
	tok := e.login("root").AccessToken
	if _, err := mgr.Create("app", "services:\n  web:\n    image: x\n", ""); err != nil {
		t.Fatal(err)
	}
	if err := e.h.Deployments.Set(context.Background(), "app", "local", "deployed"); err != nil {
		t.Fatal(err)
	}
	dir, err := mgr.Dir("app")
	if err != nil {
		t.Fatal(err)
	}
	writeOutside(t, dir, "compose.prod.yaml", "services:\n  web:\n    extends: {file: base.yaml, service: base}\n")
	writeOutside(t, dir, "base.yaml", "services:\n  base:\n    image: x\n")

	rr := e.do(http.MethodPost, "/stacks/app/deploy?environment=prod", tok, nil)
	if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "base.yaml") || !strings.Contains(rr.Body.String(), "compose.prod.yaml") {
		t.Fatalf("unconfirmed override and extends target, both listed: %d %s", rr.Code, rr.Body)
	}
	if rr := e.do(http.MethodPost, "/stacks/app/deploy?environment=prod&confirm_external="+confirmTokenOf(t, rr), tok, nil); rr.Code != http.StatusOK {
		t.Fatalf("confirmed: %d %s", rr.Code, rr.Body)
	}
	writeOutside(t, dir, "base.yaml", "services:\n  base:\n    image: x\n    privileged: true\n")
	if rr := e.do(http.MethodPost, "/stacks/app/deploy?environment=prod", tok, nil); rr.Code != http.StatusConflict {
		t.Fatalf("extends target changed by a container: %d %s", rr.Code, rr.Body)
	}
	if calls := local.took(); len(calls) != 1 {
		t.Errorf("calls = %v", calls)
	}
}

// A stack whose current file names too many others can't be deployed, but
// going back to a version that doesn't has to work.
func TestRollbackFromAFileOverTheLimit(t *testing.T) {
	local := &filesHost{}
	e := targetHostEnv(t, &projectHost{}, &projectHost{}, "app")
	local.id = "local"
	e.h.Hosts = host.NewFixedRegistry(local)
	e.h.Audit = audit.NewService(e.db, "")
	if err := e.h.Deployments.Set(t.Context(), "app", "local", "deployed"); err != nil {
		t.Fatal(err)
	}
	id, err := e.h.DeployHistory.Record(t.Context(), "app", "local", "services: {web: {image: x}}\n", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := e.h.Stacks.Dir("app")
	if err != nil {
		t.Fatal(err)
	}
	var files strings.Builder
	for i := range 200 {
		fmt.Fprintf(&files, "{path: e%d.env, required: false},", i)
		writeOutside(t, dir, fmt.Sprintf("e%d.env", i), "A=1\n")
	}
	if _, err := e.h.Stacks.Update("app", "services: {web: {image: x, env_file: ["+files.String()+"]}}\n", ""); err != nil {
		t.Fatal(err)
	}
	e.user("root", "admin")
	tok := e.login("root").AccessToken
	if rr := e.do(http.MethodPost, "/api/v1/stacks/app/deploy", tok, nil); rr.Code != http.StatusBadRequest {
		t.Fatalf("deploy over the limit: %d %s", rr.Code, rr.Body)
	}
	if rr := e.do(http.MethodPost, fmt.Sprintf("/api/v1/stacks/app/deployments/%d/rollback", id), tok, nil); rr.Code != http.StatusOK {
		t.Fatalf("rollback: %d %s", rr.Code, rr.Body)
	}
	if calls := local.took(); !slices.Equal(calls, []string{"deploy app"}) {
		t.Errorf("calls = %v", calls)
	}
}

// COMPOSE_PROFILES switches a service on only on the compose engine; its
// env_file is confirmed and sent there, and not asked about on classic.
func TestDeployConfirmsFilesOfAnActiveProfile(t *testing.T) {
	for _, engine := range []compose.Engine{compose.EngineCompose, compose.EngineClassic} {
		t.Run(string(engine), func(t *testing.T) {
			local := &filesHost{recordingHost: recordingHost{id: "local"}, engine: engine}
			e := targetHostEnv(t, &projectHost{}, &projectHost{}, "other")
			e.h.Hosts = host.NewFixedRegistry(local)
			e.h.Stacks.SetSumStore(stacks.NewSumStore(e.db))
			e.h.Audit = audit.NewService(e.db, "")
			if _, err := e.h.Stacks.Create("app", "services:\n  web:\n    image: x\n  db:\n    image: x\n    profiles: [data]\n    env_file: db.env\n", "COMPOSE_PROFILES=data\n"); err != nil {
				t.Fatal(err)
			}
			if err := e.h.Deployments.Set(t.Context(), "app", "local", "deployed"); err != nil {
				t.Fatal(err)
			}
			dir, err := e.h.Stacks.Dir("app")
			if err != nil {
				t.Fatal(err)
			}
			writeOutside(t, dir, "db.env", "PW=one\n")
			e.user("root", "admin")
			tok := e.login("root").AccessToken
			rr := e.do(http.MethodPost, "/api/v1/stacks/app/deploy", tok, nil)
			if engine == compose.EngineClassic {
				if rr.Code != http.StatusOK || len(local.got[0]) != 0 {
					t.Fatalf("deploy: %d %s, files %v", rr.Code, rr.Body, local.got)
				}
				return
			}
			if rr.Code != http.StatusConflict {
				t.Fatalf("deploy: %d %s, want a confirmation", rr.Code, rr.Body)
			}
			rr = e.do(http.MethodPost, "/api/v1/stacks/app/deploy?confirm_external="+confirmTokenOf(t, rr), tok, nil)
			if rr.Code != http.StatusOK {
				t.Fatalf("confirmed: %d %s", rr.Code, rr.Body)
			}
			if got := string(local.got[0]["db.env"]); got != "PW=one\n" {
				t.Errorf("the host got %q", got)
			}
		})
	}
}
