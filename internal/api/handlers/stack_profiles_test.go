package handlers

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"testing"

	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/config"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

func newStacksManager(t *testing.T) *stacks.Manager {
	t.Helper()
	m, err := stacks.NewManager(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	return m
}

// The admin check for Dockmesh's own volumes has to see a service that
// only COMPOSE_PROFILES switches on.
func TestMountsOfFilesReadsActiveProfiles(t *testing.T) {
	h := &Handlers{Stacks: newStacksManager(t)}
	const yaml = "services:\n  web:\n    image: x\n    volumes: [site:/s]\n  db:\n    image: x\n    profiles: [data]\n    volumes: [db:/d]\nvolumes:\n  site: {name: site}\n  db: {name: dockmesh-caddy-data}\n"
	for _, tt := range []struct {
		env  string
		want bool
	}{{"COMPOSE_PROFILES=data\n", true}, {"", false}} {
		m, err := h.mountsOfFiles(t.Context(), "app", yaml, tt.env, compose.EngineClassic, compose.EngineCompose)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(m.Volumes, "site") || slices.Contains(m.Volumes, "dockmesh-caddy-data") != tt.want {
			t.Errorf("env %q: volumes %v", tt.env, m.Volumes)
		}
	}
}

func TestAdoptRefusesFoldersOfKeyAndGenesisFiles(t *testing.T) {
	h := &Handlers{Stacks: newStacksManager(t), RestoreConfig: &config.Config{
		TLSKeyFile: "/etc/ssl/dockmesh/server.key", AuditGenesisPath: "/srv/audit/genesis",
	}}
	got := h.adoptRefusedDirs()
	for _, want := range []string{"/etc/ssl/dockmesh", "/srv/audit"} {
		if !slices.Contains(got, want) {
			t.Errorf("%s is missing in %v", want, got)
		}
	}
	if slices.Contains(got, "") || slices.Contains(got, ".") {
		t.Errorf("unset paths are listed: %v", got)
	}
}

func TestSwitchCheckReadsEnvFileWithAnOverride(t *testing.T) {
	e := newAuthzEnv(t)
	e.h.Stacks = newStacksManager(t)
	if _, err := e.h.Stacks.Create("app", "services:\n  web:\n    image: x\n    env_file: web.env\n", ""); err != nil {
		t.Fatal(err)
	}
	dir, err := e.h.Stacks.Dir("app")
	if err != nil {
		t.Fatal(err)
	}
	writeOutside(t, dir, "web.env", "A=1\n")
	writeOutside(t, dir, "compose.prod.yaml", "services:\n  web:\n    mem_limit: 64m\n")
	writeOutside(t, dir, filepath.Base(stacks.MetaFileName), `{"active_environment":"prod"}`)
	id := e.user("root", "admin").ID
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req = req.WithContext(middleware.WithIdentity(req.Context(), middleware.Identity{UserID: id, Access: e.h.Roles.AccessFor(id)}))
	out := e.h.checkStackSwitch(req, "app", rbac.Resource{}, nil)
	if out.Error != "" || len(out.NowApplied) != 1 || out.NowApplied[0].Key != "mem_limit" {
		t.Errorf("check: %+v", out)
	}
}
