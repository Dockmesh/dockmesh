package handlers

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/backup"
	"github.com/dockmesh/dockmesh/internal/config"
	"github.com/dockmesh/dockmesh/internal/operations"
	"github.com/dockmesh/dockmesh/internal/rbac"
)

// A run without a recorded checksum is only restored once the caller
// confirms it; asking doesn't record an operation, and callers without
// access to the run are refused.
func TestRestoreOfRunWithoutChecksumAPI(t *testing.T) {
	e := newBackupRunHostEnv(t)
	e.h.Backups = backup.NewService(e.db, nil, nil, nil, backup.SystemPaths{})
	e.h.Audit = audit.NewService(e.db, t.TempDir()+"/genesis")
	e.h.Operations = operations.New(e.db)
	e.h.RestoreConfig = &config.Config{DBPath: t.TempDir() + "/dockmesh.db"}
	e.router.Group(func(r chi.Router) {
		r.Use(middleware.NewAuth(e.h.Auth))
		r.Use(e.h.StackScope)
		r.With(middleware.RequirePerm(rbac.PermBackupsRestore)).Post("/backups/runs/{id}/restore", e.h.RestoreBackup)
		r.With(middleware.RequirePerm(rbac.PermBackupsRestore)).Post("/backups/runs/{id}/restore-stack", e.h.RestoreStackBackup)
		r.With(middleware.RequirePerm(rbac.PermSystemUpdate)).Post("/restore/system", e.h.StageSystemRestore)
	})
	for _, stmt := range []string{
		`INSERT INTO backup_jobs (id, name, target_type, host_id, sources) VALUES (1, 'db', 'local', 'local', '[]')`,
		`INSERT INTO backup_runs (id, job_id, job_name, host_id, status, target_path, sources_json) VALUES
			(5, 1, 'db', 'local', 'success', 'a', '[{"type":"volume","name":"data"}]'),
			(6, 1, 'db', 'local', 'success', 'b', '[{"type":"stack","name":"web"}]'),
			(7, 1, 'db', 'local', 'success', 'c', '[{"type":"system","name":""}]'),
			(8, 1, 'db', 'local', 'failed', 'd', '[{"type":"volume","name":"data"}]')`,
	} {
		if _, err := e.db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	e.user("viewer1", "viewer")
	boss, scoped, viewer := e.login("boss").AccessToken, e.login("thadmin").AccessToken, e.login("viewer1").AccessToken
	accept := map[string]any{"accept_unverified": true}

	for _, tt := range []struct {
		name, path, who string
		body            map[string]any
		want            int
		unverified      bool
	}{
		{"volume", "/backups/runs/5/restore", boss, nil, http.StatusConflict, true},
		{"volume, scoped to another host", "/backups/runs/5/restore", scoped, accept, http.StatusForbidden, false},
		{"volume, viewer", "/backups/runs/5/restore", viewer, accept, http.StatusForbidden, false},
		{"stack", "/backups/runs/6/restore-stack", boss, nil, http.StatusConflict, true},
		{"stack, scoped to another host", "/backups/runs/6/restore-stack", scoped, accept, http.StatusForbidden, false},
		{"stack, viewer", "/backups/runs/6/restore-stack", viewer, accept, http.StatusForbidden, false},
		{"system", "/restore/system", boss, map[string]any{"run_id": 7}, http.StatusConflict, true},
		{"system, scoped", "/restore/system", scoped, map[string]any{"run_id": 7, "accept_unverified": true}, http.StatusForbidden, false},
		{"failed run, confirmed", "/backups/runs/8/restore", boss, accept, http.StatusConflict, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rr := e.do(http.MethodPost, tt.path, tt.who, tt.body)
			var body struct{ Error, Code string }
			_ = json.Unmarshal(rr.Body.Bytes(), &body)
			if rr.Code != tt.want || (body.Code == "backup_unverified") != tt.unverified {
				t.Fatalf("%d %s, want %d, unverified %v", rr.Code, rr.Body, tt.want, tt.unverified)
			}
			if tt.unverified && !strings.Contains(body.Error, "no recorded checksum") {
				t.Errorf("message %q", body.Error)
			}
		})
	}
	var ops int
	if err := e.db.QueryRow(`SELECT COUNT(*) FROM operations WHERE ref IN (?, ?)`, operations.BackupRunRef(5), operations.BackupRunRef(6)).Scan(&ops); err != nil || ops != 0 {
		t.Errorf("%d operations recorded for refused restores: %v", ops, err)
	}
	for _, tt := range []struct {
		path string
		body map[string]any
	}{
		{"/backups/runs/5/restore", accept},
		{"/restore/system", map[string]any{"run_id": 7, "accept_unverified": true}},
	} {
		if rr := e.do(http.MethodPost, tt.path, boss, tt.body); rr.Code < 400 || strings.Contains(rr.Body.String(), "backup_unverified") {
			t.Errorf("confirmed %s: %d %s, want the missing host or archive to stop it", tt.path, rr.Code, rr.Body)
		}
	}
}
