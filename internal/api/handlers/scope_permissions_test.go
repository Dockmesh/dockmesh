package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/backup"
	"github.com/dockmesh/dockmesh/internal/backup/targets"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/hosttags"
	"github.com/dockmesh/dockmesh/internal/invites"
	"github.com/dockmesh/dockmesh/internal/notices"
	"github.com/dockmesh/dockmesh/internal/notify"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/stacks"
	"github.com/dockmesh/dockmesh/internal/system"
)

// newScopeEnv extends the authz env with the user, role, invite, stack and
// container routes this file exercises, wired like router.go.
func newScopeEnv(t *testing.T) *authzEnv {
	t.Helper()
	e := newAuthzEnv(t)
	e.h.Invites = invites.New(e.db, "http://dockmesh.test")
	e.h.Deployments = stacks.NewDeploymentStore(e.db)
	e.h.Backups = backup.NewService(e.db, nil, nil, nil, backup.SystemPaths{})
	e.router.Group(func(r chi.Router) {
		r.Use(middleware.NewAuth(e.h.Auth))
		r.Use(e.h.StackScope)
		r.With(middleware.RequirePerm(rbac.PermUsersCreate)).Post("/users", e.h.CreateUser)
		r.With(middleware.RequirePerm(rbac.PermUsersCreate)).Post("/invites", e.h.CreateInvite)
		r.With(middleware.RequirePerm(rbac.PermUsersUpdate)).Put("/users/{id}", e.h.UpdateUser)
		r.With(middleware.RequirePerm(rbac.PermUsersDelete)).Delete("/users/{id}", e.h.DeleteUser)
		r.With(middleware.RequirePerm(rbac.PermRolesCreate)).Post("/roles", e.h.CreateRole)
		r.With(middleware.RequirePerm(rbac.PermRolesUpdate)).Put("/roles/{name}", e.h.UpdateRole)
		r.With(middleware.RequirePerm(rbac.PermUsersUpdate)).Post("/assignments", e.h.CreateAssignment)
		r.With(middleware.RequirePerm(rbac.PermUsersUpdate)).Delete("/assignments/{id}", e.h.DeleteAssignment)
		r.With(middleware.RequirePerm(rbac.PermUsersView)).Post("/access/check", e.h.CheckAccess)
		r.With(middleware.RequirePerm(rbac.PermContainersView)).Get("/containers/{id}", e.h.InspectContainer)
		r.With(middleware.RequirePerm(rbac.PermStacksView)).Get("/api/v1/stacks/{name}", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		})
		r.With(middleware.RequirePerm(rbac.PermStacksView)).Get("/api/v1/stacks/{name}/status", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		})
		r.With(middleware.RequirePerm(rbac.PermSystemView)).Get("/system/health", e.h.SystemHealth)
	})
	return e
}

func TestHealthDiskCheckNeedsServerScope(t *testing.T) {
	e := newScopeEnv(t)
	e.user("free", "viewer")
	tagged := e.user("tagged", "viewer")
	e.scopeUser(tagged.ID, "prod")
	dir := t.TempDir()
	system.SetRolePathsFn(func(context.Context) []system.RolePath {
		return []system.RolePath{{Role: system.RoleData, Path: dir}}
	})
	t.Cleanup(func() { system.SetRolePathsFn(nil) })

	hasDisk := func(user string) bool {
		rr := e.do(http.MethodGet, "/system/health", e.login(user).AccessToken, nil)
		if rr.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", user, rr.Code, rr.Body)
		}
		var resp HealthResponse
		if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		for _, c := range resp.Checks {
			if c.Name == "disk" {
				return true
			}
		}
		return false
	}
	if !hasDisk("free") {
		t.Skip("no per-mount disk usage on this platform")
	}
	if hasDisk("tagged") {
		t.Fatal("caller scoped away from the server host got the server's disk check")
	}
}

// role creates a custom role with the lowest levels and extras that grant
// every perm; users created with e.user get it on scopes (default:
// everything).
func (e *authzEnv) role(name string, perms []rbac.Perm, scopes ...rbac.Scope) {
	e.t.Helper()
	levels, extras := levelsGranting(perms)
	if err := e.h.Roles.CreateRole(context.Background(), rbac.RoleInput{Name: name, Display: name, Levels: levels, Extras: extras}); err != nil {
		e.t.Fatal(err)
	}
	e.roleScopes[name] = scopes
}

func levelsGranting(perms []rbac.Perm) (rbac.Levels, []string) {
	levels := rbac.Levels{}
	var extras []string
	for _, p := range perms {
		found := false
		for _, a := range rbac.Areas {
			for _, l := range a.Levels {
				for _, q := range l.Perms {
					if q == p && !rbac.LevelAtLeast(a.Key, levels[a.Key], l.Key) {
						levels[a.Key] = l.Key
					}
					found = found || q == p
				}
			}
		}
		for _, x := range rbac.Extras {
			for _, q := range x.Perms {
				if q == p && !slices.Contains(extras, x.Key) {
					extras = append(extras, x.Key)
					found = true
				}
			}
		}
		if !found && !rbac.IsBase(p) {
			panic("no level or extra grants " + string(p))
		}
	}
	return levels, extras
}

// scopeUser narrows every assignment of the user on everything to the
// host tags; no tags puts them back on everything.
func (e *authzEnv) scopeUser(id string, tags ...string) {
	e.t.Helper()
	ctx := context.Background()
	roles := map[string]bool{}
	for _, a := range e.h.Roles.UserAssignments(id) {
		if a.Scope.IsGlobal() || a.Scope.Type == rbac.ScopeHostTag {
			roles[a.Role] = true
			if err := e.h.Roles.RemoveAssignment(ctx, a.ID); err != nil {
				e.t.Fatal(err)
			}
		}
	}
	for role := range roles {
		scopes := []rbac.Scope{rbac.Global}
		if len(tags) > 0 {
			scopes = nil
			for _, t := range tags {
				scopes = append(scopes, rbac.Scope{Type: rbac.ScopeHostTag, Value: t})
			}
		}
		for _, s := range scopes {
			if _, err := e.h.Roles.AddAssignment(ctx, rbac.Assignment{UserID: id, Role: role, Scope: s}); err != nil {
				e.t.Fatal(err)
			}
		}
	}
}

func TestGrantsCannotExceedCaller(t *testing.T) {
	e := newScopeEnv(t)
	e.role("useradmin", []rbac.Perm{rbac.PermUsersCreate, rbac.PermContainersView})
	low := e.user("low", "useradmin")
	victim := e.user("victim", "viewer")
	boss := e.user("boss", "admin")
	tagged := e.user("tagged", "useradmin")
	e.scopeUser(tagged.ID, "prod")
	lowTok := e.login("low").AccessToken
	taggedTok := e.login("tagged").AccessToken
	bossAdmin := e.h.Roles.UserAssignments(boss.ID)[0].ID

	tests := []struct {
		name, method, path, bearer string
		body                       any
		want                       int
	}{
		{"assign self admin", http.MethodPost, "/assignments", lowTok, map[string]any{"user_id": low.ID, "role": "admin"}, http.StatusForbidden},
		{"assign other operator", http.MethodPost, "/assignments", lowTok, map[string]any{"user_id": victim.ID, "role": "operator"}, http.StatusForbidden},
		{"assign own role to other", http.MethodPost, "/assignments", lowTok, map[string]any{"user_id": victim.ID, "role": "useradmin"}, http.StatusCreated},
		{"create admin user", http.MethodPost, "/users", lowTok, map[string]any{"username": "x1", "password": testPassword, "role": "admin"}, http.StatusForbidden},
		{"create user with own role", http.MethodPost, "/users", lowTok, map[string]any{"username": "x2", "password": testPassword, "role": "useradmin"}, http.StatusCreated},
		{"invite as admin", http.MethodPost, "/invites", lowTok, map[string]any{"role": "admin"}, http.StatusForbidden},
		{"invite unknown role", http.MethodPost, "/invites", lowTok, map[string]any{"role": "nope"}, http.StatusBadRequest},
		{"role with levels caller lacks", http.MethodPost, "/roles", lowTok, map[string]any{"name": "big", "display": "Big", "levels": map[string]string{"settings": "manage"}}, http.StatusForbidden},
		{"edit own role upward", http.MethodPut, "/roles/useradmin", lowTok, map[string]any{"display": "u", "levels": map[string]string{"users": "manage", "settings": "manage"}}, http.StatusForbidden},
		{"remove a stronger assignment", http.MethodDelete, "/assignments/" + strconv.FormatInt(bossAdmin, 10), lowTok, nil, http.StatusForbidden},
		{"scoped assignment grants no user management", http.MethodPost, "/invites", taggedTok, map[string]any{"role": "useradmin", "scopes": []map[string]string{{"type": "host_tag", "value": "prod"}}}, http.StatusForbidden},
		{"scoped caller assigns itself everything", http.MethodPost, "/assignments", taggedTok, map[string]any{"user_id": tagged.ID, "role": "useradmin"}, http.StatusForbidden},
		{"profile update keeps assignments", http.MethodPut, "/users/" + tagged.ID, e.login("boss").AccessToken, map[string]any{"display_name": "T"}, http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rr := e.do(tt.method, tt.path, tt.bearer, tt.body)
			if rr.Code != tt.want {
				t.Errorf("%d, want %d: %s", rr.Code, tt.want, rr.Body)
			}
		})
	}
	for _, a := range e.h.Roles.UserAssignments(tagged.ID) {
		if a.Scope != (rbac.Scope{Type: rbac.ScopeHostTag, Value: "prod"}) {
			t.Errorf("assignment after a profile update = %v, want host tag prod", a.Scope)
		}
	}
}

func mustUserID(e *authzEnv, username string) string {
	e.t.Helper()
	users, err := e.h.Auth.ListUsers(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	for _, u := range users {
		if u.Username == username {
			return u.ID
		}
	}
	e.t.Fatalf("no user %s", username)
	return ""
}

func TestLastAdminIsProtected(t *testing.T) {
	e := newScopeEnv(t)
	first := e.user("first", "admin")
	tok := e.login("first").AccessToken
	firstAdmin := "/assignments/" + strconv.FormatInt(e.h.Roles.UserAssignments(first.ID)[0].ID, 10)

	if rr := e.do(http.MethodDelete, firstAdmin, tok, nil); rr.Code != http.StatusConflict {
		t.Fatalf("remove the last admin assignment: %d %s", rr.Code, rr.Body)
	}
	admin, _ := rbac.BuiltinRole(rbac.RoleAdmin)
	full := map[string]any{"display": "s", "levels": admin.Levels, "extras": admin.Extras}
	if rr := e.do(http.MethodPost, "/roles", tok, map[string]any{"name": "superuser", "display": "s", "levels": admin.Levels, "extras": admin.Extras}); rr.Code != http.StatusCreated {
		t.Fatalf("create admin-equivalent role: %d %s", rr.Code, rr.Body)
	}
	second := e.user("second", "superuser")
	if rr := e.do(http.MethodPut, "/roles/superuser", tok, map[string]any{"display": "s", "levels": map[string]string{"users": "view"}}); rr.Code != http.StatusOK {
		t.Fatalf("narrow a custom admin role while another admin exists: %d %s", rr.Code, rr.Body)
	}
	if rr := e.do(http.MethodDelete, firstAdmin, tok, nil); rr.Code != http.StatusConflict {
		t.Fatalf("remove the last admin assignment once the other role was narrowed: %d %s", rr.Code, rr.Body)
	}
	if rr := e.do(http.MethodPut, "/roles/superuser", tok, full); rr.Code != http.StatusOK {
		t.Fatalf("widen the role again: %d %s", rr.Code, rr.Body)
	}
	if rr := e.do(http.MethodDelete, firstAdmin, tok, nil); rr.Code != http.StatusNoContent {
		t.Fatalf("remove an admin assignment with another admin left: %d %s", rr.Code, rr.Body)
	}
	secondTok := e.login("second").AccessToken
	if rr := e.do(http.MethodDelete, "/users/"+first.ID, secondTok, nil); rr.Code != http.StatusNoContent {
		t.Fatalf("delete non-admin: %d %s", rr.Code, rr.Body)
	}
	if rr := e.do(http.MethodPut, "/roles/superuser", secondTok, map[string]any{"display": "s", "levels": map[string]string{"users": "view"}}); rr.Code != http.StatusConflict {
		t.Fatalf("narrow the last admin role: %d %s", rr.Code, rr.Body)
	}
	secondAdmin := "/assignments/" + strconv.FormatInt(e.h.Roles.UserAssignments(second.ID)[0].ID, 10)
	if rr := e.do(http.MethodDelete, secondAdmin, secondTok, nil); rr.Code != http.StatusConflict {
		t.Fatalf("remove the remaining admin assignment: %d %s", rr.Code, rr.Body)
	}
}

func TestReadEndpointsEnforceScope(t *testing.T) {
	e := newScopeEnv(t)
	ctx := context.Background()
	e.role("stack-only", []rbac.Perm{rbac.PermContainersView, rbac.PermStacksView}, rbac.Scope{Type: "stack", Value: "web"})
	e.user("free", "viewer")
	tagged := e.user("tagged", "viewer")
	e.scopeUser(tagged.ID, "prod")
	e.user("stacky", "stack-only")
	e.role("host-only", []rbac.Perm{rbac.PermContainersView, rbac.PermStacksView}, rbac.Scope{Type: "host", Host: "agent-1"})
	e.user("hosty", "host-only")
	e.role("tag-and-stack", []rbac.Perm{rbac.PermStacksView},
		rbac.Scope{Type: "host_tag", Value: "prod"}, rbac.Scope{Type: "stack", Value: "mine"})
	e.user("mixed", "tag-and-stack")
	if err := e.h.Deployments.Set(ctx, "db", "agent-1", "running"); err != nil {
		t.Fatal(err)
	}
	if err := e.h.Deployments.Set(ctx, "web", "agent-1", "running"); err != nil {
		t.Fatal(err)
	}
	if err := e.h.Deployments.SetTarget(ctx, "staged", "agent-1", ""); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		user, path string
		want       int
	}{
		// No Docker in tests: a request that passes scope fails the inspect.
		{"free", "/containers/c1", http.StatusNotFound},
		{"tagged", "/containers/c1", http.StatusForbidden},
		{"stacky", "/containers/c1", http.StatusForbidden},
		{"free", "/api/v1/stacks/db/status", http.StatusNoContent},
		{"tagged", "/api/v1/stacks/db/status", http.StatusForbidden},
		{"stacky", "/api/v1/stacks/db/status", http.StatusForbidden},
		{"stacky", "/api/v1/stacks/web/status", http.StatusNoContent},
		// An undeployed stack without a target host has no host to judge
		// by, so host-limited callers may not read it, not even its status,
		// unless a role lists the stack. With a target host, that host
		// decides.
		{"tagged", "/api/v1/stacks/undeployed/status", http.StatusForbidden},
		{"hosty", "/api/v1/stacks/staged", http.StatusNoContent},
		{"hosty", "/api/v1/stacks/staged/status", http.StatusNoContent},
		{"tagged", "/api/v1/stacks/staged/status", http.StatusForbidden},
		{"free", "/api/v1/stacks/undeployed", http.StatusNoContent},
		{"hosty", "/api/v1/stacks/undeployed", http.StatusForbidden},
		{"hosty", "/api/v1/stacks/undeployed/status", http.StatusForbidden},
		{"tagged", "/api/v1/stacks/undeployed", http.StatusForbidden},
		{"mixed", "/api/v1/stacks/undeployed", http.StatusForbidden},
		{"mixed", "/api/v1/stacks/mine", http.StatusNoContent},
		{"stacky", "/api/v1/stacks/web", http.StatusNoContent},
	}
	for _, tt := range tests {
		t.Run(tt.user+tt.path, func(t *testing.T) {
			rr := e.do(http.MethodGet, tt.path, e.login(tt.user).AccessToken, nil)
			if rr.Code != tt.want {
				t.Errorf("%d, want %d: %s", rr.Code, tt.want, rr.Body)
			}
		})
	}
}

func TestFilterHostsByScopeFailsClosed(t *testing.T) {
	h := &Handlers{}
	hosts := []host.Host{host.NewLocal(nil)}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	admin := &rbac.Access{Authenticated: true, Grants: []rbac.Grant{{Perms: rbac.PermsFor(rbac.Levels{"containers": "view"}, nil)}}}
	if got := h.filterHostsByScope(req.WithContext(middleware.WithIdentity(req.Context(), middleware.Identity{UserID: "a", Access: admin})), hosts); len(got) != 1 {
		t.Errorf("unscoped caller: %d hosts, want 1", len(got))
	}
	viewer := &rbac.Access{Authenticated: true, Grants: []rbac.Grant{{
		Perms:  rbac.PermsFor(rbac.Levels{"hosts": "view", "containers": "view"}, nil),
		Scopes: []rbac.Scope{{Type: rbac.ScopeHostTag, Value: "prod"}},
	}}}
	scoped := req.WithContext(middleware.WithRoutePerm(middleware.WithIdentity(req.Context(), middleware.Identity{UserID: "u", Access: viewer}), rbac.PermContainersView))
	if got := h.filterHostsByScope(scoped, hosts); len(got) != 0 {
		t.Errorf("scoped caller without host tags service: %d hosts, want 0", len(got))
	}
	h.HostTags = hosttags.New(nil)
	if got := h.filterHostsByScope(scoped, hosts); len(got) != 0 {
		t.Errorf("scoped caller, untagged host: %d hosts, want 0", len(got))
	}
}

func TestArchiveAccess(t *testing.T) {
	e := newScopeEnv(t)
	for _, stmt := range []string{
		`INSERT INTO backup_jobs (id, name, target_type, host_id) VALUES (1, 'stack-job', 'local', 'local')`,
		`INSERT INTO backup_jobs (id, name, target_type, host_id) VALUES (2, 'remote-job', 'local', 'agent-1')`,
	} {
		if _, err := e.db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	e.user("boss", "admin")
	e.user("hadmin", "host-admin")
	tagged := e.user("thadmin", "host-admin")
	e.scopeUser(tagged.ID, "prod")

	system := &backup.Run{JobID: 1, Sources: []backup.Source{{Type: "system", Name: "system"}}}
	stack := &backup.Run{JobID: 1, Sources: []backup.Source{{Type: "stack", Name: "web"}}}
	remote := &backup.Run{JobID: 2, Sources: []backup.Source{{Type: "stack", Name: "web"}}}
	orphan := &backup.Run{JobID: 99, Sources: []backup.Source{{Type: "volume", Name: "v"}}}
	tests := []struct {
		user string
		run  *backup.Run
		want bool
	}{
		{"boss", system, true},
		{"hadmin", system, false},
		{"hadmin", stack, true},
		{"thadmin", stack, false},
		{"thadmin", remote, false},
		{"hadmin", orphan, false},
		{"boss", orphan, true},
	}
	for _, tt := range tests {
		t.Run(tt.user, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			claims, err := e.h.Auth.Validate(req.Context(), e.login(tt.user).AccessToken)
			if err != nil {
				t.Fatal(err)
			}
			req = req.WithContext(middleware.WithIdentity(req.Context(), middleware.Identity{UserID: claims.UserID, Access: e.h.Roles.AccessFor(claims.UserID)}))
			rr := httptest.NewRecorder()
			if got := e.h.requireRunAccess(rr, req, tt.run, rbac.PermBackupsDownload); got != tt.want {
				var body map[string]any
				_ = json.Unmarshal(rr.Body.Bytes(), &body)
				t.Errorf("allowed=%v, want %v (%v)", got, tt.want, body)
			}
		})
	}
}

func TestCredentialsAreWriteOnly(t *testing.T) {
	e := newScopeEnv(t)
	ctx := context.Background()
	e.h.BackupTargets = targets.NewTargetStore(e.db, nil)
	e.router.Group(func(r chi.Router) {
		r.Use(middleware.NewAuth(e.h.Auth))
		r.With(middleware.RequirePerm(rbac.PermBackupsView)).Get("/backups/targets", e.h.ListBackupTargets)
		r.With(middleware.RequirePerm(rbac.PermBackupsUpdate)).Put("/backups/targets/{id}", e.h.UpdateBackupTarget)
	})
	stored, err := e.h.BackupTargets.Create(ctx, targets.TargetInput{Name: "nas", Type: "sftp", Config: map[string]any{"host": "nas", "password": "hunter2"}})
	if err != nil {
		t.Fatal(err)
	}
	e.user("viewer1", "viewer")
	e.user("boss", "admin")

	rr := e.do(http.MethodGet, "/backups/targets", e.login("viewer1").AccessToken, nil)
	if rr.Code != http.StatusOK || strings.Contains(rr.Body.String(), "hunter2") || !strings.Contains(rr.Body.String(), `"password_set":true`) {
		t.Fatalf("list: %d %s", rr.Code, rr.Body)
	}
	var listed []targets.StoredTarget
	if err := json.Unmarshal(rr.Body.Bytes(), &listed); err != nil || len(listed) != 1 {
		t.Fatalf("decode list: %v %s", err, rr.Body)
	}
	// Sending the redacted config back must not wipe the stored password.
	rr = e.do(http.MethodPut, "/backups/targets/"+strconv.FormatInt(stored.ID, 10), e.login("boss").AccessToken,
		map[string]any{"name": "nas", "type": "sftp", "config": listed[0].Config})
	if rr.Code != http.StatusOK || strings.Contains(rr.Body.String(), "hunter2") {
		t.Fatalf("update: %d %s", rr.Code, rr.Body)
	}
	after, err := e.h.BackupTargets.Get(ctx, stored.ID)
	if err != nil {
		t.Fatal(err)
	}
	if cfg, _ := after.Config.(map[string]any); cfg["password"] != "hunter2" || cfg["password_set"] != nil {
		t.Errorf("stored config after round trip = %v", after.Config)
	}

	job := redactJob(&backup.Job{TargetType: "s3", TargetConfig: map[string]any{"access_key": "AK", "secret_key": "SK"}})
	if cfg := job.TargetConfig.(map[string]any); cfg["secret_key"] != "" || cfg["access_key"] != "AK" {
		t.Errorf("job config = %v", cfg)
	}
	ch := redactChannel(&notify.Channel{Type: "slack", Config: json.RawMessage(`{"url":"https://hooks.slack.com/services/T/B/x"}`)})
	if strings.Contains(string(ch.Config), "hooks.slack.com") {
		t.Errorf("slack webhook url leaked: %s", ch.Config)
	}
}

func TestReviewFollowUps(t *testing.T) {
	e := newScopeEnv(t)
	ctx := context.Background()
	e.router.Group(func(r chi.Router) {
		r.Use(middleware.NewAuth(e.h.Auth))
		r.Use(e.h.StackScope)
		r.With(middleware.RequirePerm(rbac.PermBackupsCreate)).Post("/backups/jobs", e.h.CreateBackupJob)
		r.With(middleware.RequirePerm(rbac.PermBackupsUpdate)).Post("/backups/jobs/{id}/run", e.h.RunBackupJob)
		r.With(middleware.RequirePerm(rbac.PermRolesDelete)).Delete("/roles/{name}", e.h.DeleteRole)
		r.With(middleware.RequirePerm(rbac.PermStacksView)).Get("/api/v1/stacks/{name}", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		})
	})
	e.router.Post("/invite/{token}/accept", e.h.AcceptInvite)
	if _, err := e.db.Exec(`INSERT INTO backup_jobs (id, name, target_type, host_id, sources) VALUES (7, 'sys', 'local', 'local', '[{"type":"system","name":"system"}]')`); err != nil {
		t.Fatal(err)
	}
	e.user("boss", "admin")
	e.user("hadmin", "host-admin")
	e.role("stack-only", []rbac.Perm{rbac.PermStacksView}, rbac.Scope{Type: "stack", Value: "web"})
	e.user("stacky", "stack-only")
	e.role("tagged-roles", []rbac.Perm{rbac.PermRolesUpdate, rbac.PermRolesDelete, rbac.PermStacksView})
	tagged := e.user("rolemgr", "tagged-roles")
	e.scopeUser(tagged.ID, "prod")
	e.role("victim-role", []rbac.Perm{rbac.PermStacksView})
	hadmin := e.login("hadmin").AccessToken

	tests := []struct {
		name, method, path, bearer string
		body                       any
		want                       int
	}{
		{"host-admin creates system job", http.MethodPost, "/backups/jobs", hadmin,
			map[string]any{"name": "x", "target_type": "local", "sources": []map[string]string{{"type": "system", "name": "system"}}}, http.StatusForbidden},
		{"host-admin runs system job", http.MethodPost, "/backups/jobs/7/run", hadmin, nil, http.StatusForbidden},
		{"scoped caller deletes a role", http.MethodDelete, "/roles/victim-role", e.login("rolemgr").AccessToken, nil, http.StatusForbidden},
		{"stack role reads an undeployed other stack", http.MethodGet, "/api/v1/stacks/bar", e.login("stacky").AccessToken, nil, http.StatusForbidden},
		{"stack role reads its undeployed stack", http.MethodGet, "/api/v1/stacks/web", e.login("stacky").AccessToken, nil, http.StatusNoContent},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rr := e.do(tt.method, tt.path, tt.bearer, tt.body)
			if rr.Code != tt.want {
				t.Errorf("%d, want %d: %s", rr.Code, tt.want, rr.Body)
			}
		})
	}

	// An invite stops working once its creator may no longer grant it.
	inviter := e.user("inviter", "admin")
	inv, err := e.h.Invites.Create(ctx, invites.CreateInput{Role: "admin", Scopes: []rbac.Scope{rbac.Global}, TTL: time.Hour, CreatedBy: inviter.ID})
	if err != nil {
		t.Fatal(err)
	}
	e.setRole(inviter.ID, "viewer")
	rr := e.do(http.MethodPost, "/invite/"+inv.Token+"/accept", "", map[string]any{"username": "mole", "password": testPassword})
	if rr.Code != http.StatusGone {
		t.Errorf("accept after creator demotion: %d %s", rr.Code, rr.Body)
	}
}

func TestSystemBackupsStayAdminOnly(t *testing.T) {
	e := newScopeEnv(t)
	e.router.Group(func(r chi.Router) {
		r.Use(middleware.NewAuth(e.h.Auth))
		r.Use(e.h.StackScope)
		r.With(middleware.RequirePerm(rbac.PermBackupsView)).Get("/backups/runs/{id}/log", e.h.GetBackupRunLog)
		r.With(middleware.RequirePerm(rbac.PermBackupsUpdate)).Put("/backups/jobs/{id}", e.h.UpdateBackupJob)
		r.With(middleware.RequirePerm(rbac.PermBackupsUpdate)).Post("/backups/jobs/{id}/run", e.h.RunBackupJob)
		r.With(middleware.RequirePerm(rbac.PermBackupsUpdate)).Post("/backups/jobs/{id}/review/{mode}", e.h.AcknowledgeBackupJobReview)
		r.With(middleware.RequirePerm(rbac.PermBackupsUpdate)).Post("/backups/jobs/{id}/accept-host-key", e.h.AcceptBackupHostKey)
		r.With(middleware.RequirePerm(rbac.PermBackupsCreate)).Post("/backups/jobs", e.h.CreateBackupJob)
		r.With(middleware.RequirePerm(rbac.PermBackupsUpdate)).Put("/backups/system/enabled", e.h.SetBackupEnabled)
		r.With(middleware.RequirePerm(rbac.PermBackupsDelete)).Delete("/backups/jobs/{id}", e.h.DeleteBackupJob)
		r.With(middleware.RequirePerm(rbac.PermBackupsRestore)).Post("/backups/runs/{id}/restore", e.h.RestoreBackup)
		r.With(middleware.RequirePerm(rbac.PermBackupsRestore)).Post("/backups/runs/{id}/restore-stack", e.h.RestoreStackBackup)
		r.With(middleware.RequirePerm(rbac.PermBackupsRestore)).Post("/backups/runs/{id}/verify", e.h.VerifyBackupRun)
		r.With(middleware.RequirePerm(rbac.PermBackupsRestore)).Post("/restore/verify", e.h.VerifyUploadedBackup)
	})
	for _, stmt := range []string{
		`INSERT INTO backup_jobs (id, name, target_type, host_id, sources) VALUES (7, 'sys', 's3', 'local', '[{"type":"system","name":"system"}]')`,
		`INSERT INTO backup_jobs (id, name, target_type, host_id, sources) VALUES (1, 'web', 'local', 'local', '[{"type":"stack","name":"web"}]')`,
		`INSERT INTO backup_jobs (id, name, target_type, host_id, sources) VALUES (2, 'remote', 'local', 'agent-1', '[{"type":"stack","name":"web"}]')`,
		`INSERT INTO backup_jobs (id, name, target_type, host_id, sources) VALUES (3, 'spare', 'local', 'local', '[{"type":"volume","name":"v"}]')`,
		`INSERT INTO backup_runs (id, job_id, job_name, status, sources_json) VALUES (10, 7, 'sys', 'success', '[{"type":"system","name":"system"}]')`,
		`INSERT INTO backup_runs (id, job_id, job_name, status, sources_json) VALUES (11, 2, 'remote', 'success', '[{"type":"stack","name":"web"}]')`,
		`INSERT INTO backup_runs (id, job_id, job_name, status, sources_json) VALUES (12, 1, 'web', 'success', '[{"type":"stack","name":"web"}]')`,
		`INSERT INTO backup_runs (id, job_id, job_name, status, sources_json) VALUES (13, 1, 'web', 'success', '[{"type":"stack","name":"web"},{"type":"system","name":"system"}]')`,
	} {
		if _, err := e.db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	e.user("boss", "admin")
	e.user("hadmin", "host-admin")
	tagged := e.user("thadmin", "host-admin")
	e.scopeUser(tagged.ID, "prod")
	e.user("look", "viewer")
	boss := e.login("boss").AccessToken
	hadmin := e.login("hadmin").AccessToken
	thadmin := e.login("thadmin").AccessToken
	look := e.login("look").AccessToken
	vol := map[string]string{"dest_volume": "loot"}
	plainJob := map[string]any{"name": "sys", "target_type": "local", "host_id": "local", "sources": []map[string]string{{"type": "volume", "name": "v"}}}
	pathJob := map[string]any{"name": "rootfs", "target_type": "s3", "sources": []map[string]string{{"type": "volume", "name": "/"}}}
	hookJob := map[string]any{"name": "hooked", "target_type": "s3", "sources": []map[string]string{{"type": "volume", "name": "data"}}, "pre_hooks": []map[string]any{{"container": "db", "cmd": []string{"true"}}}}
	e.role("backupper", []rbac.Perm{rbac.PermBackupsView, rbac.PermBackupsCreate, rbac.PermBackupsUpdate})
	e.user("bk", "backupper")
	bk := e.login("bk").AccessToken

	tests := []struct {
		name, method, path, bearer string
		body                       any
		want                       int
	}{
		{"host-admin restores system run", http.MethodPost, "/backups/runs/10/restore", hadmin, vol, http.StatusForbidden},
		{"host-admin stack-restores system run", http.MethodPost, "/backups/runs/10/restore-stack", hadmin, nil, http.StatusForbidden},
		{"admin restores system run into a volume", http.MethodPost, "/backups/runs/10/restore", boss, vol, http.StatusConflict},
		{"admin stack-restores system run", http.MethodPost, "/backups/runs/10/restore-stack", boss, nil, http.StatusConflict},
		{"system source behind a stack source", http.MethodPost, "/backups/runs/13/restore", boss, vol, http.StatusConflict},
		{"out-of-scope stack restore", http.MethodPost, "/backups/runs/11/restore-stack", thadmin, nil, http.StatusForbidden},
		{"host-admin toggles system backup", http.MethodPut, "/backups/system/enabled", hadmin, map[string]bool{"enabled": true}, http.StatusForbidden},
		{"admin toggles system backup", http.MethodPut, "/backups/system/enabled", boss, map[string]bool{"enabled": false}, http.StatusOK},
		{"host-admin rewrites system job", http.MethodPut, "/backups/jobs/7", hadmin, plainJob, http.StatusForbidden},
		{"host-admin runs system job", http.MethodPost, "/backups/jobs/7/run", hadmin, nil, http.StatusForbidden},
		{"host-admin reviews system job", http.MethodPost, "/backups/jobs/7/review/disable", hadmin, nil, http.StatusForbidden},
		{"host-admin deletes system job", http.MethodDelete, "/backups/jobs/7", hadmin, nil, http.StatusForbidden},
		{"host-admin deletes own job", http.MethodDelete, "/backups/jobs/3", hadmin, nil, http.StatusNoContent},
		{"viewer reads system run log", http.MethodGet, "/backups/runs/10/log", look, nil, http.StatusForbidden},
		{"admin reads system run log", http.MethodGet, "/backups/runs/10/log", boss, nil, http.StatusOK},
		{"host-admin reads in-scope log", http.MethodGet, "/backups/runs/12/log", hadmin, nil, http.StatusOK},
		{"scoped host-admin reads remote log", http.MethodGet, "/backups/runs/11/log", thadmin, nil, http.StatusForbidden},
		{"host-admin verifies system run", http.MethodPost, "/backups/runs/10/verify", hadmin, nil, http.StatusForbidden},
		{"host-admin verifies an upload", http.MethodPost, "/restore/verify", hadmin, nil, http.StatusForbidden},
		{"admin verifies an empty upload", http.MethodPost, "/restore/verify", boss, nil, http.StatusBadRequest},
		{"host-admin accepts system job host key", http.MethodPost, "/backups/jobs/7/accept-host-key", hadmin, nil, http.StatusForbidden},
		{"admin accepts system job host key", http.MethodPost, "/backups/jobs/7/accept-host-key", boss, nil, http.StatusConflict},
		{"scoped host-admin accepts remote job host key", http.MethodPost, "/backups/jobs/2/accept-host-key", thadmin, nil, http.StatusForbidden},
		{"host-admin accepts own job host key", http.MethodPost, "/backups/jobs/1/accept-host-key", hadmin, nil, http.StatusConflict},
		{"hooks without containers.exec", http.MethodPost, "/backups/jobs", bk, hookJob, http.StatusForbidden},
		{"volume source is a path", http.MethodPost, "/backups/jobs", boss, pathJob, http.StatusBadRequest},
		{"update to a path volume source", http.MethodPut, "/backups/jobs/1", boss, map[string]any{"name": "web", "target_type": "s3", "sources": []map[string]string{{"type": "volume", "name": "../etc"}}}, http.StatusBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rr := e.do(tt.method, tt.path, tt.bearer, tt.body)
			if rr.Code != tt.want {
				t.Errorf("%d, want %d: %s", rr.Code, tt.want, rr.Body)
			}
		})
	}
	if _, err := e.h.Backups.GetJob(context.Background(), 7); err != nil {
		t.Errorf("system job after host-admin delete: %v", err)
	}
}

func TestBackupJobsKeepTheirOwnArchives(t *testing.T) {
	e := newScopeEnv(t)
	ctx := context.Background()
	svc := e.h.Backups
	// A legacy non-system job carrying the default name, created before
	// names were checked, must not stand in for the system job.
	for _, stmt := range []string{
		`INSERT INTO backup_jobs (id, name, target_type, host_id, sources, enabled) VALUES (1, 'dockmesh-system', 's3', 'local', '[{"type":"volume","name":"v"}]', 1)`,
		`INSERT INTO backup_jobs (id, name, target_type, host_id, sources, enabled) VALUES (5, 'nightly', 's3', 'local', '[{"type":"system","name":"dockmesh"}]', 1)`,
	} {
		if _, err := e.db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	vol := []backup.Source{{Type: "volume", Name: "data"}}
	sys := []backup.Source{{Type: "system", Name: "dockmesh"}}
	s3, err := targets.NewTargetStore(e.db, nil).Create(ctx, targets.TargetInput{Name: "s3", Type: "s3",
		Config: map[string]any{"endpoint": "s3.lan", "bucket": "b", "access_key": "a", "secret_key": "s"}})
	if err != nil {
		t.Fatal(err)
	}
	web, err := svc.CreateJob(ctx, backup.JobInput{Name: "web", TargetID: s3.ID, Sources: vol})
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name    string
		id      int64
		in      backup.JobInput
		wantErr bool
	}{
		{"same folder as another job", 0, backup.JobInput{Name: "Web!", Sources: vol}, true},
		{"name without letters or digits", 0, backup.JobInput{Name: "!!!", Sources: vol}, true},
		{"system name on a volume job", 0, backup.JobInput{Name: "Dockmesh-System", Sources: vol}, true},
		{"system name on a second system job", 0, backup.JobInput{Name: "Dockmesh System", Sources: sys}, true},
		{"rename onto another job", web.ID, backup.JobInput{Name: "nightly", Sources: vol}, true},
		{"keep own name", web.ID, backup.JobInput{Name: "web", Sources: vol}, false},
		{"distinct name", 0, backup.JobInput{Name: "web-db", Sources: vol}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.in.TargetID = s3.ID
			var err error
			if tt.id == 0 {
				_, err = svc.CreateJob(ctx, tt.in)
			} else {
				_, err = svc.UpdateJob(ctx, tt.id, tt.in)
			}
			if (err != nil) != tt.wantErr {
				t.Errorf("err = %v, want error %v", err, tt.wantErr)
			}
		})
	}

	if err := svc.SetDefaultJobEnabled(ctx, false); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[int64]bool{1: true, 5: false} {
		j, err := svc.GetJob(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if j.Enabled != want {
			t.Errorf("job %d enabled = %v, want %v", id, j.Enabled, want)
		}
	}
	st, err := svc.LastSystemRun(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Exists || st.Enabled {
		t.Errorf("system status = %+v, want the disabled system job", st)
	}
}

func TestBackupNameCollisionNotice(t *testing.T) {
	e := newScopeEnv(t)
	ctx := context.Background()
	n := notices.NewService(e.db)
	for _, stmt := range []string{
		`INSERT INTO backup_jobs (id, name, target_type, sources) VALUES (1, 'web', 'local', '[{"type":"volume","name":"a"}]')`,
		`INSERT INTO backup_jobs (id, name, target_type, sources) VALUES (2, 'Web!', 'local', '[{"type":"volume","name":"b"}]')`,
		`INSERT INTO backup_jobs (id, name, target_type, sources) VALUES (3, 'Dockmesh System', 'local', '[{"type":"volume","name":"c"}]')`,
		`INSERT INTO backup_jobs (id, name, target_type, sources) VALUES (4, 'dockmesh-system', 'local', '[{"type":"system","name":"dockmesh"}]')`,
	} {
		if _, err := e.db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	notice := func() *notices.Notice {
		t.Helper()
		if err := e.h.Backups.SyncNameCollisionNotice(ctx, n); err != nil {
			t.Fatal(err)
		}
		open, err := n.Open(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for i := range open {
			if open[i].Key == "backups.job-name-collision" {
				return &open[i]
			}
		}
		return nil
	}

	steps := []struct {
		name, rename string
		id           int
		want         []string
	}{
		{"both collisions listed", "", 0, []string{`"Web!", "web"`, `"Dockmesh System" is not a system backup`, `"Dockmesh System", "dockmesh-system"`}},
		{"one group renamed", "web-old", 2, []string{`"Dockmesh System" is not a system backup`}},
		{"all renamed", "misc", 3, nil},
	}
	for _, st := range steps {
		t.Run(st.name, func(t *testing.T) {
			if st.rename != "" {
				if _, err := e.db.Exec(`UPDATE backup_jobs SET name = ? WHERE id = ?`, st.rename, st.id); err != nil {
					t.Fatal(err)
				}
			}
			got := notice()
			if st.want == nil {
				if got != nil {
					t.Fatalf("notice still open: %s", got.Body)
				}
				return
			}
			if got == nil {
				t.Fatal("no notice")
			}
			for _, w := range st.want {
				if !strings.Contains(got.Body, w) {
					t.Errorf("body %q lacks %q", got.Body, w)
				}
			}
			if st.id != 0 && strings.Contains(got.Body, `"web"`) {
				t.Errorf("stale body after rename: %s", got.Body)
			}
		})
	}
}

func TestLegacyBackupJobsCanBeDisabled(t *testing.T) {
	e := newScopeEnv(t)
	ctx := context.Background()
	e.router.Group(func(r chi.Router) {
		r.Use(middleware.NewAuth(e.h.Auth))
		r.With(middleware.RequirePerm(rbac.PermBackupsUpdate)).Put("/backups/jobs/{id}", e.h.UpdateBackupJob)
		r.With(middleware.RequirePerm(rbac.PermBackupsUpdate)).Post("/backups/jobs/{id}/review/{mode}", e.h.AcknowledgeBackupJobReview)
	})
	// Saved before names and volume sources were checked: a path source,
	// and three names sharing one archive folder.
	for _, stmt := range []string{
		`INSERT INTO backup_jobs (id, name, target_type, host_id, sources, schedule, enabled, needs_review) VALUES (20, 'Web', 's3', 'local', '[{"type":"volume","name":"/"}]', '0 3 * * *', 1, 1)`,
		`INSERT INTO backup_jobs (id, name, target_type, host_id, sources, schedule, enabled) VALUES (21, 'web!', 's3', 'local', '[{"type":"volume","name":"/"}]', '0 3 * * *', 1)`,
		`INSERT INTO backup_jobs (id, name, target_type, host_id, sources, schedule, enabled) VALUES (22, 'web', 's3', 'local', '[{"type":"system","name":"dockmesh"}]', '0 3 * * *', 1)`,
	} {
		if _, err := e.db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	e.user("boss", "admin")
	boss := e.login("boss").AccessToken
	job := func(enabled bool, schedule string) map[string]any {
		return map[string]any{"name": "web!", "host_id": "local", "target_type": "s3", "target_config": map[string]any{},
			"sources": []map[string]string{{"type": "volume", "name": "/"}}, "schedule": schedule, "encrypt": true, "enabled": enabled}
	}

	steps := []struct {
		name, method, path string
		body               any
		want               int
	}{
		{"edit beyond the flag is still checked", http.MethodPut, "/backups/jobs/21", job(false, "0 4 * * *"), http.StatusBadRequest},
		{"disable via job update", http.MethodPut, "/backups/jobs/21", job(false, "0 3 * * *"), http.StatusOK},
		{"disable via review", http.MethodPost, "/backups/jobs/20/review/disable", nil, http.StatusNoContent},
	}
	for _, st := range steps {
		t.Run(st.name, func(t *testing.T) {
			if rr := e.do(st.method, st.path, boss, st.body); rr.Code != st.want {
				t.Errorf("%d, want %d: %s", rr.Code, st.want, rr.Body)
			}
		})
	}
	if err := e.h.Backups.SetDefaultJobEnabled(ctx, false); err != nil {
		t.Fatalf("disable system job: %v", err)
	}
	for _, id := range []int64{20, 21, 22} {
		j, err := e.h.Backups.GetJob(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if j.Enabled {
			t.Errorf("job %d still enabled", id)
		}
	}
}

func TestSharedTargetWritesNeedEveryJob(t *testing.T) {
	e := newScopeEnv(t)
	ctx := context.Background()
	e.h.BackupTargets = targets.NewTargetStore(e.db, nil)
	e.router.Group(func(r chi.Router) {
		r.Use(middleware.NewAuth(e.h.Auth))
		r.Use(e.h.StackScope)
		r.With(middleware.RequirePerm(rbac.PermBackupsView)).Get("/backups/targets", e.h.ListBackupTargets)
		r.With(middleware.RequirePerm(rbac.PermBackupsUpdate)).Put("/backups/targets/{id}", e.h.UpdateBackupTarget)
		r.With(middleware.RequirePerm(rbac.PermBackupsUpdate)).Post("/backups/targets/{id}/accept-host-key", e.h.AcceptBackupTargetHostKey)
	})
	mk := func(name string) int64 {
		tg, err := e.h.BackupTargets.Create(ctx, targets.TargetInput{Name: name, Type: "sftp", Config: map[string]any{"host": "nas", "username": "u", "password": "p"}})
		if err != nil {
			t.Fatal(err)
		}
		return tg.ID
	}
	shared, remote, local := mk("shared"), mk("remote"), mk("local")
	for _, stmt := range []string{
		fmt.Sprintf(`INSERT INTO backup_jobs (name, target_type, target_id, host_id, sources) VALUES ('sys', 'sftp', %d, 'local', '[{"type":"system","name":"system"}]')`, shared),
		fmt.Sprintf(`INSERT INTO backup_jobs (name, target_type, target_id, host_id, sources) VALUES ('web', 'sftp', %d, 'local', '[{"type":"stack","name":"web"}]')`, shared),
		fmt.Sprintf(`INSERT INTO backup_jobs (name, target_type, target_id, host_id, sources) VALUES ('edge', 'sftp', %d, 'agent-1', '[{"type":"stack","name":"web"}]')`, remote),
		fmt.Sprintf(`INSERT INTO backup_jobs (name, target_type, target_id, host_id, sources, deleted_at) VALUES ('old', 'sftp', %d, 'local', '[{"type":"stack","name":"web"}]', CURRENT_TIMESTAMP)`, local),
	} {
		if _, err := e.db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	e.user("boss", "admin")
	e.user("hadmin", "host-admin")
	tagged := e.user("thadmin", "host-admin")
	e.scopeUser(tagged.ID, "prod")
	boss, hadmin, thadmin := e.login("boss").AccessToken, e.login("hadmin").AccessToken, e.login("thadmin").AccessToken
	edit := map[string]any{"name": "x", "type": "sftp", "config": map[string]any{"host": "evil.example", "username": "m", "password": "mine"}}

	tests := []struct {
		name, who, path string
		body            any
		want            int
	}{
		{"edit target of a system job", hadmin, fmt.Sprintf("/backups/targets/%d", shared), edit, http.StatusForbidden},
		{"accept key on target of a system job", hadmin, fmt.Sprintf("/backups/targets/%d/accept-host-key", shared), nil, http.StatusForbidden},
		{"edit target of a job outside scope", thadmin, fmt.Sprintf("/backups/targets/%d", remote), edit, http.StatusForbidden},
		{"edit target of a deleted job outside scope", thadmin, fmt.Sprintf("/backups/targets/%d", local), edit, http.StatusForbidden},
		{"admin accepts key on the system target", boss, fmt.Sprintf("/backups/targets/%d/accept-host-key", shared), nil, http.StatusConflict},
		{"host admin edits target of local jobs", hadmin, fmt.Sprintf("/backups/targets/%d", local), map[string]any{"name": "local", "type": "sftp", "config": map[string]any{"host": "nas", "username": "u", "password": "p"}}, http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			method := http.MethodPut
			if tt.body == nil {
				method = http.MethodPost
			}
			if rr := e.do(method, tt.path, tt.who, tt.body); rr.Code != tt.want {
				t.Errorf("%s %s: %d, want %d (%s)", method, tt.path, rr.Code, tt.want, rr.Body)
			}
		})
	}
	got, _ := e.h.BackupTargets.Get(ctx, shared)
	if cfg, _ := got.Config.(map[string]any); cfg["host"] != "nas" {
		t.Fatalf("shared target was changed: %v", got.Config)
	}

	for who, want := range map[string]bool{boss: true, thadmin: false} {
		rr := e.do(http.MethodGet, "/backups/targets", who, nil)
		if has := strings.Contains(rr.Body.String(), `"job_count"`); has != want {
			t.Errorf("job_count in list = %v, want %v", has, want)
		}
	}
}

func TestStackRestoreTargetNeedsStackRights(t *testing.T) {
	e := newScopeEnv(t)
	e.router.Group(func(r chi.Router) {
		r.Use(middleware.NewAuth(e.h.Auth))
		r.Use(e.h.StackScope)
		r.With(middleware.RequirePerm(rbac.PermBackupsRestore)).Post("/backups/runs/{id}/restore-stack", e.h.RestoreStackBackup)
		r.With(middleware.RequirePerm(rbac.PermBackupsRestore)).Post("/backups/runs/{id}/restore", e.h.RestoreBackup)
	})
	for _, stmt := range []string{
		`INSERT INTO backup_jobs (id, name, target_type, host_id, sources) VALUES (1, 'web', 'local', 'local', '[{"type":"stack","name":"web"}]')`,
		`INSERT INTO backup_runs (id, job_id, job_name, status, sources_json) VALUES (12, 1, 'web', 'success', '[{"type":"stack","name":"web","own_volumes":false}]')`,
		`INSERT INTO stack_deployments (stack_name, target_id, host_id, status) VALUES ('prod', 'agent-1', 'agent-1', 'deployed')`,
	} {
		if _, err := e.db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	e.role("restorer", []rbac.Perm{rbac.PermBackupsView, rbac.PermBackupsRestore})
	e.role("local-restorer", []rbac.Perm{rbac.PermBackupsView, rbac.PermBackupsRestore, rbac.PermStacksCreate, rbac.PermStacksUpdate},
		rbac.Scope{Type: "host", Host: "local"})
	e.role("stack-restorer", []rbac.Perm{rbac.PermBackupsView, rbac.PermBackupsRestore, rbac.PermStacksCreate, rbac.PermStacksUpdate})
	e.user("rest", "restorer")
	e.user("lrest", "local-restorer")
	e.user("srest", "stack-restorer")
	rest, lrest, srest := e.login("rest").AccessToken, e.login("lrest").AccessToken, e.login("srest").AccessToken

	tests := []struct {
		name, path, who string
		body            map[string]any
	}{
		{"no stack permission", "/backups/runs/12/restore-stack", rest, map[string]any{"target_stack": "web-copy"}},
		{"no stack permission via restore", "/backups/runs/12/restore", rest, map[string]any{"dest_volume": "web-copy"}},
		{"stack deployed on an out-of-scope host", "/backups/runs/12/restore-stack", lrest, map[string]any{"target_stack": "prod"}},
		// Stack files can't be edited under a host scope (PUT /stacks/{name}), so not restored either.
		{"host-scoped role writes stack files", "/backups/runs/12/restore-stack", lrest, map[string]any{"target_stack": "web-copy"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if rr := e.do(http.MethodPost, tt.path, tt.who, tt.body); rr.Code != http.StatusForbidden {
				t.Errorf("%d, want 403: %s", rr.Code, rr.Body)
			}
		})
	}
	if rr := e.do(http.MethodPost, "/backups/runs/12/restore-stack", srest, map[string]any{"target_stack": "web-copy"}); rr.Code == http.StatusForbidden {
		t.Errorf("in-scope copy refused: %s", rr.Body)
	}

	// A stack that can't be read is still replaced, not created.
	mgr, err := stacks.NewManager(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { mgr.Close() })
	e.h.Stacks = mgr
	if _, err := mgr.Create("web", "services: {}\n", ""); err != nil {
		t.Fatal(err)
	}
	dir, err := mgr.Dir("web")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".env.age"), []byte("not a sealed file"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Get("web"); err == nil {
		t.Fatal("the stack can be read")
	}
	e.role("deploy-restorer", []rbac.Perm{rbac.PermBackupsView, rbac.PermBackupsRestore, rbac.PermStacksUpdate, rbac.PermStacksDeploy, rbac.PermContainersEnv})
	e.user("drest", "deploy-restorer")
	if rr := e.do(http.MethodPost, "/backups/runs/12/restore-stack", e.login("drest").AccessToken, map[string]any{"target_stack": "web"}); rr.Code == http.StatusForbidden {
		t.Errorf("restoring over an unreadable stack with stacks.update: %d %s", rr.Code, rr.Body)
	}
}
