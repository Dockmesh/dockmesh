package handlers

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/backup"
	"github.com/dockmesh/dockmesh/internal/rbac"
)

// Restoring a stack's run under another name shows its .env to whoever
// reads that stack, so it needs the right to read the source's .env.
func TestRestoreUnderAnotherNameNeedsSourceEnv(t *testing.T) {
	e := newBackupRunHostEnv(t)
	e.h.Backups = backup.NewService(e.db, nil, nil, nil, backup.SystemPaths{})
	e.router.Group(func(r chi.Router) {
		r.Use(middleware.NewAuth(e.h.Auth))
		r.With(middleware.RequirePerm(rbac.PermBackupsRestore)).Post("/backups/runs/{id}/restore", e.h.RestoreBackup)
		r.With(middleware.RequirePerm(rbac.PermBackupsRestore)).Post("/backups/runs/{id}/restore-stack", e.h.RestoreStackBackup)
	})
	for _, stmt := range []string{
		`INSERT INTO backup_jobs (id, name, target_type, host_id, sources) VALUES (1, 'web', 'local', 'local', '[]')`,
		`INSERT INTO backup_runs (id, job_id, job_name, host_id, status, target_path, sources_json) VALUES (6, 1, 'web', 'local', 'success', 'b', '[{"type":"stack","name":"web","own_volumes":false}]')`,
	} {
		if _, err := e.db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	e.role("restorer", []rbac.Perm{rbac.PermBackupsRestore})
	e.role("web-env", []rbac.Perm{rbac.PermContainersEnv}, rbac.Scope{Type: rbac.ScopeStack, Value: "web"})
	e.role("web-deploy", []rbac.Perm{rbac.PermStacksDeploy}, rbac.Scope{Type: rbac.ScopeStack, Value: "web"})
	e.role("mine", []rbac.Perm{rbac.PermStacksCreate, rbac.PermStacksUpdate, rbac.PermStacksDeploy}, rbac.Scope{Type: rbac.ScopeStack, Value: "mine"})
	e.role("web-edit", []rbac.Perm{rbac.PermStacksCreate, rbac.PermStacksUpdate}, rbac.Scope{Type: rbac.ScopeStack, Value: "web"})
	assign := func(user string, roles ...string) string {
		id := e.user(user, "restorer").ID
		for _, role := range roles {
			for _, scope := range e.roleScopes[role] {
				if _, err := e.h.Roles.AddAssignment(context.Background(), rbac.Assignment{UserID: id, Role: role, Scope: scope}); err != nil {
					t.Fatal(err)
				}
			}
		}
		return e.login(user).AccessToken
	}
	other, reader, deployer := assign("other", "mine"), assign("reader", "mine", "web-env"), assign("dep", "mine", "web-deploy")
	same := assign("same", "web-edit")

	for _, tt := range []struct {
		name, who, target string
		refused           bool
	}{
		{"no access to the source", other, "mine", true},
		{"may read the source's .env", reader, "mine", false},
		{"may deploy the source", deployer, "mine", false},
		{"in place", same, "", false},
	} {
		for _, path := range []string{"/backups/runs/6/restore", "/backups/runs/6/restore-stack"} {
			t.Run(tt.name+" "+path, func(t *testing.T) {
				// A caller who gets past the access checks is asked about the
				// missing checksum.
				rr := e.do(http.MethodPost, path, tt.who, map[string]any{"target_stack": tt.target})
				if tt.refused && (rr.Code != http.StatusForbidden || !strings.Contains(rr.Body.String(), "read its environment")) {
					t.Fatalf("%d %s, want 403", rr.Code, rr.Body)
				}
				if !tt.refused && !strings.Contains(rr.Body.String(), "backup_unverified") {
					t.Fatalf("%d %s, want the restore to pass the access checks", rr.Code, rr.Body)
				}
			})
		}
	}
}

func TestClusterRestoreUnderAnotherNameNeedsSourceEnv(t *testing.T) {
	e := newClusterBackupEnv(t)
	e.user("boss", "admin")
	if rr := e.do(http.MethodPost, "/backups/jobs", e.login("boss").AccessToken, clusterJobBody("stk", "stack", "swarmapp")); rr.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rr.Code, rr.Body)
	}
	if _, err := e.db.Exec(`INSERT INTO backup_runs (id, job_id, job_name, host_id, cluster_id, status, sources_json)
		SELECT 61, id, name, '', 'c1', 'success', sources FROM backup_jobs WHERE name = 'stk'`); err != nil {
		t.Fatal(err)
	}
	e.role("restorer", []rbac.Perm{rbac.PermBackupsRestore})
	e.role("mine", []rbac.Perm{rbac.PermStacksCreate, rbac.PermStacksUpdate}, rbac.Scope{Type: rbac.ScopeStack, Value: "mine"})
	id := e.user("other", "restorer").ID
	if _, err := e.h.Roles.AddAssignment(context.Background(), rbac.Assignment{UserID: id, Role: "mine", Scope: e.roleScopes["mine"][0]}); err != nil {
		t.Fatal(err)
	}
	rr := e.do(http.MethodPost, "/backups/runs/61/restore-stack", e.login("other").AccessToken, map[string]any{"target_stack": "mine"})
	if rr.Code != http.StatusForbidden || !strings.Contains(rr.Body.String(), "read its environment") {
		t.Fatalf("%d %s, want 403", rr.Code, rr.Body)
	}
}
