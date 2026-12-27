package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/backup"
	"github.com/dockmesh/dockmesh/internal/clusters"
	"github.com/dockmesh/dockmesh/internal/rbac"
)

// newClusterBackupEnv adds cluster c1 (nodes n1 on agent-1, n2 without
// agent) with the Swarm stack swarmapp to the backup host env. Its volume
// app_data has a copy on n1; ghost exists nowhere.
func newClusterBackupEnv(t *testing.T) *authzEnv {
	t.Helper()
	e := newBackupHostEnv(t)
	ctx := context.Background()
	e.h.Clusters = clusters.New(e.db, swarmHosts{})
	if _, err := e.db.Exec(`INSERT INTO clusters (id, name, origin_host) VALUES ('c1', 'prod', 'agent-1');
		INSERT INTO cluster_memberships (host_id, cluster_id, node_id, role) VALUES ('agent-1', 'c1', 'n1', 'manager')`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.h.Stacks.Create("swarmapp", "services:\n  app:\n    image: nginx\n", ""); err != nil {
		t.Fatal(err)
	}
	if err := e.h.Deployments.SetCluster(ctx, "swarmapp", "c1", "deployed"); err != nil {
		t.Fatal(err)
	}
	e.h.clusterPlan = func(_ context.Context, in backup.JobInput) (*backup.ClusterPlan, error) {
		plan := &backup.ClusterPlan{ClusterID: in.ClusterID, Volumes: []backup.PlanVolume{}, Warnings: []string{}, Blockers: []backup.PlanBlocker{}}
		switch name := in.Sources[0].Name; name {
		case "ghost":
			plan.Blockers = append(plan.Blockers, backup.PlanBlocker{Code: backup.BlockVolumeMissing, Volume: name, Message: "missing"})
		default:
			plan.Volumes = append(plan.Volumes, backup.PlanVolume{Name: name, Class: backup.ClassLocal, Services: []string{},
				Copies: []backup.PlanCopy{{NodeID: "n1", NodeName: "m1", HostID: "agent-1", Entry: "volumes/" + name + "@n1.tar.gz"}}})
		}
		return plan, nil
	}
	e.router.Group(func(r chi.Router) {
		r.Use(middleware.NewAuth(e.h.Auth))
		r.Use(e.h.StackScope)
		r.With(middleware.RequirePerm(rbac.PermBackupsView)).Post("/backups/preview", e.h.PreviewBackupJob)
		r.With(middleware.RequirePerm(rbac.PermBackupsView)).Get("/backups/jobs", e.h.ListBackupJobs)
		r.With(middleware.RequirePerm(rbac.PermBackupsView)).Get("/backups/runs", e.h.ListBackupRuns)
		r.With(middleware.RequirePerm(rbac.PermBackupsView)).Get("/backups/runs/{id}", e.h.GetBackupRun)
		r.With(middleware.RequirePerm(rbac.PermBackupsRestore)).Post("/backups/runs/{id}/restore", e.h.RestoreBackup)
		r.With(middleware.RequirePerm(rbac.PermBackupsRestore)).Post("/backups/runs/{id}/restore-stack", e.h.RestoreStackBackup)
		r.With(middleware.RequirePerm(rbac.PermBackupsRestore)).Post("/backups/runs/{id}/restore-plan", e.h.PlanClusterRestore)
		r.With(middleware.RequirePerm(rbac.PermBackupsDelete)).Delete("/backups/jobs/{id}", e.h.DeleteBackupJob)
		r.With(middleware.RequirePerm(rbac.PermBackupsRun)).Post("/backups/jobs/{id}/run", e.h.RunBackupJob)
	})
	return e
}

func clusterJobBody(name, kind, src string) map[string]any {
	b := backupJobBody(name, "", kind, src)
	b["cluster_id"] = "c1"
	return b
}

// clusterUser gives a new user role on cluster c1 only.
func (e *authzEnv) clusterUser(name, role string) string {
	e.t.Helper()
	u := e.user(name, role)
	ctx := context.Background()
	for _, a := range e.h.Roles.UserAssignments(u.ID) {
		if err := e.h.Roles.RemoveAssignment(ctx, a.ID); err != nil {
			e.t.Fatal(err)
		}
	}
	if _, err := e.h.Roles.AddAssignment(ctx, rbac.Assignment{UserID: u.ID, Role: role, Scope: rbac.Scope{Type: rbac.ScopeCluster, Host: "c1"}}); err != nil {
		e.t.Fatal(err)
	}
	return e.login(name).AccessToken
}

// Built-in roles on the cluster scope: Host Admin manages cluster jobs,
// the view roles list and preview them, and a host scope on one of the
// cluster's nodes reaches none of it.
func TestClusterBackupScopeMatrix(t *testing.T) {
	e := newClusterBackupEnv(t)
	e.user("boss", "admin")
	boss := e.login("boss").AccessToken
	rr := e.do(http.MethodPost, "/backups/jobs", boss, clusterJobBody("swarm-vol", "volume", "app_data"))
	if rr.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rr.Code, rr.Body)
	}
	if _, err := e.db.Exec(`INSERT INTO backup_runs (id, job_id, job_name, host_id, cluster_id, status, sources_json)
		SELECT 50, id, name, '', 'c1', 'success', sources FROM backup_jobs WHERE name = 'swarm-vol'`); err != nil {
		t.Fatal(err)
	}
	node := e.user("nodeadmin", rbac.RoleHostAdmin)
	e.scopeUser(node.ID, "prod")
	tokens := map[string]string{
		rbac.RoleHostAdmin: e.clusterUser("cadmin", rbac.RoleHostAdmin),
		rbac.RoleDeployer:  e.clusterUser("cdeploy", rbac.RoleDeployer),
		rbac.RoleOperator:  e.clusterUser("coper", rbac.RoleOperator),
		rbac.RoleViewer:    e.clusterUser("cview", rbac.RoleViewer),
		"node host-admin":  e.login("nodeadmin").AccessToken,
	}
	type call struct {
		method, path string
		body         any
	}
	preview := call{http.MethodPost, "/backups/preview", clusterJobBody("p", "volume", "app_data")}
	create := call{http.MethodPost, "/backups/jobs", clusterJobBody("x", "volume", "app_data")}
	run := call{http.MethodGet, "/backups/runs/50", nil}
	restore := call{http.MethodPost, "/backups/runs/50/restore", map[string]any{}}
	restorePlan := call{http.MethodPost, "/backups/runs/50/restore-plan", map[string]any{}}
	// The fixture run recorded no copies, so a caller who gets past the
	// checks is told it can't be restored.
	tests := []struct {
		role                                     string
		preview, create, run, restore, plan, del int
		listed                                   bool
	}{
		{rbac.RoleHostAdmin, 200, 201, 200, 409, 409, 204, true},
		{rbac.RoleDeployer, 200, 403, 200, 403, 403, 403, true},
		{rbac.RoleOperator, 200, 403, 200, 403, 403, 403, true},
		{rbac.RoleViewer, 200, 403, 200, 403, 403, 403, true},
		{"node host-admin", 403, 403, 404, 403, 403, 403, false},
	}
	for _, tt := range tests {
		t.Run(tt.role, func(t *testing.T) {
			tok := tokens[tt.role]
			for _, c := range []struct {
				call
				want int
			}{{preview, tt.preview}, {create, tt.create}, {run, tt.run}, {restore, tt.restore}, {restorePlan, tt.plan}} {
				body := c.body
				if c.path == "/backups/jobs" {
					body = clusterJobBody("x-"+strings.ReplaceAll(tt.role, " ", "-"), "volume", "app_data")
				}
				if rr := e.do(c.method, c.path, tok, body); rr.Code != c.want {
					t.Errorf("%s %s: %d, want %d: %s", c.method, c.path, rr.Code, c.want, rr.Body)
				}
			}
			rr := e.do(http.MethodGet, "/backups/jobs", tok, nil)
			if listed := strings.Contains(rr.Body.String(), `"swarm-vol"`); listed != tt.listed {
				t.Errorf("job listed %v, want %v: %s", listed, tt.listed, rr.Body)
			}
			rr = e.do(http.MethodGet, "/backups/runs", tok, nil)
			if listed := strings.Contains(rr.Body.String(), `"swarm-vol"`); listed != tt.listed {
				t.Errorf("run listed %v, want %v: %s", listed, tt.listed, rr.Body)
			}
		})
	}
	var made []struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(e.do(http.MethodGet, "/backups/jobs", boss, nil).Body.Bytes(), &made); err != nil {
		t.Fatal(err)
	}
	for _, j := range made {
		if j.Name != "x-host-admin" {
			continue
		}
		for _, tt := range tests {
			want := tt.del
			if tt.role == rbac.RoleHostAdmin {
				continue
			}
			if rr := e.do(http.MethodDelete, "/backups/jobs/"+strconv.FormatInt(j.ID, 10), tokens[tt.role], nil); rr.Code != want {
				t.Errorf("%s delete: %d, want %d", tt.role, rr.Code, want)
			}
		}
		if rr := e.do(http.MethodDelete, "/backups/jobs/"+strconv.FormatInt(j.ID, 10), tokens[rbac.RoleHostAdmin], nil); rr.Code != tests[0].del {
			t.Errorf("host-admin delete: %d %s", rr.Code, rr.Body)
		}
	}
}

// Cluster jobs need their stack deployed on that cluster and a volume
// that exists on a node; Swarm stacks are refused on host jobs with a
// pointer to the cluster, and a job never moves between the two.
func TestClusterBackupJobPlacement(t *testing.T) {
	e := newClusterBackupEnv(t)
	e.user("boss", "admin")
	boss := e.login("boss").AccessToken
	hooked := clusterJobBody("hooked", "volume", "app_data")
	hooked["pre_hooks"] = []map[string]any{{"container": "db", "cmd": []string{"true"}}}
	serviceHook := clusterJobBody("svc-hooked", "volume", "app_data")
	serviceHook["pre_hooks"] = []map[string]any{{"service": "swarmapp_app", "cmd": []string{"sh", "-c", "true"}}}
	hostServiceHook := backupJobBody("host-svc-hook", "local", "volume", "data")
	hostServiceHook["pre_hooks"] = []map[string]any{{"service": "swarmapp_app", "cmd": []string{"true"}}}
	unknown := clusterJobBody("elsewhere", "volume", "app_data")
	unknown["cluster_id"] = "c9"
	tests := []struct {
		name    string
		body    map[string]any
		want    int
		cluster string
		msg     string
	}{
		{"swarm stack takes its cluster", backupJobBody("s1", "", "stack", "swarmapp"), http.StatusCreated, "c1", ""},
		{"swarm stack on a host", backupJobBody("s2", "local", "stack", "swarmapp"), http.StatusBadRequest, "", "runs on cluster c1"},
		{"host stack on the cluster", clusterJobBody("s3", "stack", "web"), http.StatusBadRequest, "", "deployed on host agent-1"},
		{"volume on a node", clusterJobBody("v1", "volume", "app_data"), http.StatusCreated, "c1", ""},
		{"volume on no node", clusterJobBody("v2", "volume", "ghost"), http.StatusBadRequest, "", "missing"},
		{"container hook on a cluster", hooked, http.StatusBadRequest, "", "names a Swarm service, not a container"},
		{"service hook on a cluster", serviceHook, http.StatusCreated, "c1", ""},
		{"service hook on a host", hostServiceHook, http.StatusBadRequest, "", "only on cluster jobs"},
		{"unknown cluster", unknown, http.StatusBadRequest, "", "unknown cluster"},
	}
	ids := map[string]int64{}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rr := e.do(http.MethodPost, "/backups/jobs", boss, tt.body)
			if rr.Code != tt.want || !strings.Contains(rr.Body.String(), tt.msg) {
				t.Fatalf("%d, want %d with %q: %s", rr.Code, tt.want, tt.msg, rr.Body)
			}
			if tt.cluster == "" {
				return
			}
			var got backup.Job
			if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if got.ClusterID != tt.cluster || got.HostID != "" {
				t.Errorf("job on host %q cluster %q", got.HostID, got.ClusterID)
			}
			ids[tt.name] = got.ID
		})
	}
	moved := backupJobBody("v1", "agent-1", "volume", "pgdata")
	if rr := e.do(http.MethodPut, "/backups/jobs/"+strconv.FormatInt(ids["volume on a node"], 10), boss, moved); rr.Code != http.StatusConflict {
		t.Errorf("moving a cluster job to a host: %d %s", rr.Code, rr.Body)
	}
}

// The stop option is saved on cluster stack jobs only, needs stacks.deploy
// on the stack as a manual scale does, and is refused when a service that
// can't be scaled to 0 mounts a backed-up volume.
func TestClusterBackupStopServices(t *testing.T) {
	e := newClusterBackupEnv(t)
	ctx := context.Background()
	mode := "replicated"
	e.h.stopCheck = func(_ context.Context, in backup.JobInput) error {
		if mode != "replicated" {
			return fmt.Errorf("%w: service %s_app runs in %s mode", backup.ErrStopServices, in.Sources[0].Name, mode)
		}
		return nil
	}
	if err := e.h.Roles.CreateRole(ctx, rbac.RoleInput{
		Name: "backup-only", Display: "Backup only", Levels: rbac.Levels{"backups": "manage", "stacks": "view"},
	}); err != nil {
		t.Fatal(err)
	}
	e.user("boss", "admin")
	boss := e.login("boss").AccessToken
	backupOnly := e.clusterUser("bonly", "backup-only")
	cadmin := e.clusterUser("cadmin", rbac.RoleHostAdmin)
	stop := func(b map[string]any) map[string]any {
		b["stop_services"] = true
		return b
	}
	tests := []struct {
		name  string
		tok   string
		body  map[string]any
		mode  string
		want  int
		msg   string
		saved bool
	}{
		{"cluster stack job", boss, stop(backupJobBody("st1", "", "stack", "swarmapp")), "replicated", http.StatusCreated, "", true},
		{"cluster host admin", cadmin, stop(backupJobBody("st2", "", "stack", "swarmapp")), "replicated", http.StatusCreated, "", true},
		{"without stacks.deploy", backupOnly, stop(backupJobBody("st3", "", "stack", "swarmapp")), "replicated", http.StatusForbidden, "out_of_scope", false},
		{"without the option", backupOnly, backupJobBody("st4", "", "stack", "swarmapp"), "replicated", http.StatusCreated, "", false},
		{"global service", boss, stop(backupJobBody("st5", "", "stack", "swarmapp")), "global", http.StatusBadRequest, "runs in global mode", false},
		{"cluster volume job", boss, stop(clusterJobBody("st6", "volume", "app_data")), "replicated", http.StatusBadRequest, "jobs that back up a stack", false},
		{"host job", boss, stop(backupJobBody("st7", "local", "volume", "data")), "replicated", http.StatusBadRequest, "jobs that back up a stack", false},
	}
	ids := map[string]int64{}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mode = tt.mode
			rr := e.do(http.MethodPost, "/backups/jobs", tt.tok, tt.body)
			if rr.Code != tt.want || !strings.Contains(rr.Body.String(), tt.msg) {
				t.Fatalf("%d, want %d with %q: %s", rr.Code, tt.want, tt.msg, rr.Body)
			}
			if rr.Code != http.StatusCreated {
				return
			}
			var got backup.Job
			if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if got.StopServices != tt.saved {
				t.Errorf("stop_services %v, want %v", got.StopServices, tt.saved)
			}
			if !tt.saved && strings.Contains(rr.Body.String(), "stop_services") {
				t.Errorf("a job without the option answers stop_services: %s", rr.Body)
			}
			ids[tt.name] = got.ID
		})
	}

	// Starting a run of a job with the stop option needs stacks.deploy too.
	runJob := func(name, tok string) int {
		return e.do(http.MethodPost, "/backups/jobs/"+strconv.FormatInt(ids[name], 10)+"/run", tok, nil).Code
	}
	if got := runJob("cluster stack job", backupOnly); got != http.StatusForbidden {
		t.Errorf("run of a stop job without stacks.deploy: %d", got)
	}
}

// A restore of a cluster run picks nodes, not a host, keeps a volume's
// name, and never writes a stack's files over a stack on another target.
func TestClusterRestoreRefusals(t *testing.T) {
	e := newClusterBackupEnv(t)
	e.user("boss", "admin")
	boss := e.login("boss").AccessToken
	ctx := context.Background()
	if _, err := e.h.Stacks.Create("hostapp", "services:\n  app:\n    image: nginx\n", ""); err != nil {
		t.Fatal(err)
	}
	if err := e.h.Deployments.Set(ctx, "hostapp", "agent-1", "deployed"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.h.Stacks.Create("staged", "services:\n  app:\n    image: nginx\n", ""); err != nil {
		t.Fatal(err)
	}
	if err := e.h.Deployments.SetTarget(ctx, "staged", "agent-1", ""); err != nil {
		t.Fatal(err)
	}
	for _, body := range []map[string]any{clusterJobBody("vol", "volume", "app_data"), clusterJobBody("stk", "stack", "swarmapp")} {
		if rr := e.do(http.MethodPost, "/backups/jobs", boss, body); rr.Code != http.StatusCreated {
			t.Fatalf("create: %d %s", rr.Code, rr.Body)
		}
	}
	if _, err := e.db.Exec(`INSERT INTO backup_runs (id, job_id, job_name, host_id, cluster_id, status, sources_json)
		SELECT CASE name WHEN 'vol' THEN 60 ELSE 61 END, id, name, '', 'c1', 'success', sources FROM backup_jobs WHERE name IN ('vol', 'stk')`); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name, path string
		body       map[string]any
		want       int
		msg        string
	}{
		{"host instead of nodes", "/backups/runs/60/restore", map[string]any{"host_id": "agent-1"}, 400, "pick the node per volume"},
		{"renamed volume", "/backups/runs/60/restore", map[string]any{"dest_volume": "other"}, 400, "restored under its own name"},
		{"volume run as stack", "/backups/runs/60/restore-stack", map[string]any{}, 400, "not a stack backup"},
		{"stack on another target", "/backups/runs/61/restore-stack", map[string]any{"target_stack": "hostapp"}, 409, "deployed elsewhere"},
		{"stack staged for a host", "/backups/runs/61/restore-stack", map[string]any{"target_stack": "staged"}, 409, "deployed elsewhere"},
		{"plan into a stack staged for a host", "/backups/runs/61/restore-plan", map[string]any{"target_stack": "staged"}, 409, "deployed elsewhere"},
		{"invalid target stack", "/backups/runs/61/restore-plan", map[string]any{"target_stack": "bad name"}, 400, "invalid stack name"},
	}
	if _, err := e.h.Stacks.Create("loose", "services:\n  app:\n    image: nginx\n", ""); err != nil {
		t.Fatal(err)
	}
	cadmin := e.clusterUser("cadmin", rbac.RoleHostAdmin)
	if rr := e.do(http.MethodPost, "/backups/runs/61/restore-stack", cadmin, map[string]any{"target_stack": "loose"}); rr.Code != http.StatusForbidden {
		t.Errorf("cluster admin into a stack without target: %d %s, want 403", rr.Code, rr.Body)
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rr := e.do(http.MethodPost, tt.path, boss, tt.body)
			if rr.Code != tt.want || !strings.Contains(rr.Body.String(), tt.msg) {
				t.Fatalf("%d %s, want %d %q", rr.Code, rr.Body, tt.want, tt.msg)
			}
		})
	}
}

// A role on one stack covers the cluster jobs that back up exactly that
// stack. It sees the stack's jobs on hosts it reaches, but can't change
// them, and no other job.
func TestStackRoleReachesOwnClusterJobOnly(t *testing.T) {
	e := newClusterBackupEnv(t)
	for _, j := range []struct{ name, sources, cluster, host string }{
		{"own", `[{"type":"stack","name":"swarmapp"}]`, "c1", ""},
		{"volume", `[{"type":"volume","name":"swarmapp_data"}]`, "c1", ""},
		{"other", `[{"type":"stack","name":"billing"}]`, "c1", ""},
		{"two-stacks", `[{"type":"stack","name":"swarmapp"},{"type":"stack","name":"billing"}]`, "c1", ""},
		{"and-volume", `[{"type":"stack","name":"swarmapp"},{"type":"volume","name":"x"}]`, "c1", ""},
		{"host-job", `[{"type":"stack","name":"swarmapp"}]`, "", "agent-1"},
		{"local-job", `[{"type":"stack","name":"swarmapp"}]`, "", "local"},
	} {
		if _, err := e.db.Exec(`INSERT INTO backup_jobs (name, target_type, sources, cluster_id, host_id) VALUES (?, 'local', ?, ?, ?)`,
			j.name, j.sources, j.cluster, j.host); err != nil {
			t.Fatal(err)
		}
		if _, err := e.db.Exec(`INSERT INTO backup_runs (job_id, job_name, host_id, cluster_id, status, sources_json)
			SELECT id, name, host_id, cluster_id, 'success', sources FROM backup_jobs WHERE name = ?`, j.name); err != nil {
			t.Fatal(err)
		}
	}
	perms := []rbac.Perm{rbac.PermBackupsView, rbac.PermBackupsRun, rbac.PermBackupsRestore, rbac.PermBackupsUpdate, rbac.PermBackupsDelete}
	for role, tt := range map[string]struct {
		scope rbac.Scope
		sees  []string
	}{
		"stack-anywhere": {rbac.Scope{Type: rbac.ScopeStack, Value: "swarmapp"}, []string{"host-job", "local-job", "own"}},
		"stack-on-c1":    {rbac.Scope{Type: rbac.ScopeStack, Host: "c1", Value: "swarmapp"}, []string{"own"}},
	} {
		e.role(role, perms, tt.scope)
		e.user("u-"+role, role)
		tok := e.login("u-" + role).AccessToken
		for _, path := range []string{"/backups/jobs", "/backups/runs"} {
			var got []struct {
				Name    string `json:"name"`
				JobName string `json:"job_name"`
			}
			rr := e.do(http.MethodGet, path, tok, nil)
			if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
				t.Fatalf("%s: %d %s", path, rr.Code, rr.Body)
			}
			var names []string
			for _, j := range got {
				names = append(names, j.Name+j.JobName)
			}
			slices.Sort(names)
			if !slices.Equal(names, tt.sees) {
				t.Errorf("%s lists %s: %v, want %v", role, path, names, tt.sees)
			}
		}
		rows, err := e.db.Query(`SELECT id, name FROM backup_jobs WHERE name <> 'own'`)
		if err != nil {
			t.Fatal(err)
		}
		others := map[int64]string{}
		for rows.Next() {
			var id int64
			var name string
			if err := rows.Scan(&id, &name); err != nil {
				t.Fatal(err)
			}
			others[id] = name
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
		for id, name := range others {
			if rr := e.do(http.MethodDelete, "/backups/jobs/"+strconv.FormatInt(id, 10), tok, nil); rr.Code != http.StatusForbidden {
				t.Errorf("%s deletes %s: %d", role, name, rr.Code)
			}
		}
		for source, want := range map[string]int{"swarmapp": http.StatusOK, "billing": http.StatusForbidden} {
			if rr := e.do(http.MethodPost, "/backups/preview", tok, clusterJobBody("p", "stack", source)); rr.Code != want {
				t.Errorf("%s previews %s: %d, want %d: %s", role, source, rr.Code, want, rr.Body)
			}
		}
	}
}
