package handlers

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/volume"

	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/backup"
	"github.com/dockmesh/dockmesh/internal/backup/targets"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/migration"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

// serverHost runs the Dockmesh server in a container with its data on the
// volume "state" next to an application on the volume "app".
type serverHost struct {
	host.Host
	listErr error
	lists   int
}

func (*serverHost) ID() string   { return "local" }
func (*serverHost) Name() string { return "local" }

func (h *serverHost) ListContainers(context.Context, bool) ([]container.Summary, error) {
	h.lists++
	if h.listErr != nil {
		return nil, h.listErr
	}
	vol := func(name string) []container.MountPoint {
		return []container.MountPoint{{Type: mount.TypeVolume, Name: name}}
	}
	return []container.Summary{
		{ID: "s", Image: host.OwnImagePrefix + "dockmesh:0.6.4", Mounts: vol("state"), Labels: map[string]string{"com.docker.compose.project": "server"}},
		{ID: "a", Image: "postgres:17", Mounts: vol("app")},
		// A backup of the application is running.
		{ID: "h", Image: "alpine", Mounts: vol("app"), Labels: map[string]string{"dockmesh.component": "backup-helper"}},
	}, nil
}

// ListVolumes answers like an agent, with decoded JSON.
func (*serverHost) ListVolumes(context.Context) ([]any, error) {
	return []any{
		map[string]any{"Name": "state", "Driver": "local"},
		map[string]any{"Name": "alias", "Driver": "local", "Options": map[string]any{"type": "none", "o": "bind", "device": stateDir}},
	}, nil
}

func (*serverHost) InspectVolume(_ context.Context, name string) (volume.Volume, error) {
	return volume.Volume{Name: name}, nil
}
func (*serverHost) RemoveVolume(context.Context, string, bool) error { return nil }
func (*serverHost) VolumeBrowseEntries(context.Context, string, string) ([]host.VolumeEntry, error) {
	return nil, nil
}
func (*serverHost) VolumeReadFile(context.Context, string, string, int64) (*host.VolumeFileResult, error) {
	return &host.VolumeFileResult{}, nil
}
func (*serverHost) VolumeDownloadFile(context.Context, string, string) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("x")), nil
}

func newOwnVolumeEnv(t *testing.T) (*authzEnv, *serverHost) {
	t.Helper()
	e := newScopeEnv(t)
	srv := &serverHost{}
	e.h.Hosts = host.NewFixedRegistry(srv)
	e.h.ownVolumeSets = nil
	mgr, err := stacks.NewManager(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	for name, compose := range map[string]string{
		"plain":  "services:\n  a:\n    image: nginx\n    volumes: [data:/d]\nvolumes:\n  data: {}\n",
		"reader": "services:\n  a:\n    image: nginx\n    volumes: [data:/d]\nvolumes:\n  data:\n    name: state\n    external: true\n",
		"server": "services:\n  a:\n    image: nginx\n",
	} {
		if _, err := mgr.Create(name, compose, ""); err != nil {
			t.Fatal(err)
		}
		if err := e.h.Deployments.Set(context.Background(), name, "local", "deployed"); err != nil {
			t.Fatal(err)
		}
	}
	e.h.Stacks = mgr
	e.h.Backups = backup.NewService(e.db, nil, mgr, nil, backup.SystemPaths{})
	e.h.Backups.SetHostResolver(backup.NewHostResolverFromRegistry(e.h.Hosts))
	e.h.BackupTargets = targets.NewTargetStore(e.db, nil)
	e.router = chi.NewRouter()
	e.router.Group(func(r chi.Router) {
		r.Use(middleware.NewAuth(e.h.Auth))
		r.Use(e.h.StackScope)
		browse := r.With(middleware.RequirePerm(rbac.PermVolumesBrowse))
		browse.Get("/volumes/{name}/browse", e.h.BrowseVolume)
		browse.Get("/volumes/{name}/browse/file", e.h.ReadVolumeFile)
		browse.Get("/volumes/{name}/browse/download", e.h.DownloadVolumeFile)
		r.With(middleware.RequirePerm(rbac.PermVolumesDelete)).Delete("/volumes/{name}", e.h.RemoveVolume)
		r.With(middleware.RequirePerm(rbac.PermBackupsCreate)).Post("/backups/jobs", e.h.CreateBackupJob)
		r.With(middleware.RequirePerm(rbac.PermBackupsUpdate)).Put("/backups/jobs/{id}", e.h.UpdateBackupJob)
		r.With(middleware.RequirePerm(rbac.PermBackupsRun)).Post("/backups/jobs/{id}/run", e.h.RunBackupJob)
		r.With(middleware.RequirePerm(rbac.PermBackupsDelete)).Delete("/backups/targets/{id}", e.h.DeleteBackupTarget)
		r.With(middleware.RequirePerm(rbac.PermBackupsDownload)).Get("/backups/runs/{id}/archive", e.h.DownloadBackupArchive)
		r.With(middleware.RequirePerm(rbac.PermBackupsView)).Get("/backups/runs/{id}/log", e.h.GetBackupRunLog)
	})
	e.user("boss", "admin")
	if err := e.h.Roles.CreateRole(context.Background(), rbac.RoleInput{
		Name: "volkeeper", Display: "Volume keeper",
		Levels: rbac.Levels{"resources": "manage", "backups": "manage"}, Extras: []string{"files", "backup_download"},
	}); err != nil {
		t.Fatal(err)
	}
	e.user("keeper", "volkeeper")
	return e, srv
}

func ownVolumeJob(kind, name string) map[string]any {
	return map[string]any{"name": "copy-" + name, "host_id": "local", "target_type": "local",
		"target_config": map[string]any{"path": "/nowhere"}, "sources": []map[string]string{{"type": kind, "name": name}}}
}

// Volumes that Dockmesh's own containers mount are for admins only,
// whatever they are named, in every call that reads, copies or removes one.
func TestMountedOwnVolumesNeedAdmin(t *testing.T) {
	e, srv := newOwnVolumeEnv(t)
	for _, stmt := range []string{
		`INSERT INTO backup_targets (id, name, type) VALUES (1, 'own', 'local'), (2, 'app', 'local')`,
		`INSERT INTO backup_jobs (id, name, target_type, target_id, sources) VALUES (1, 'own', 'local', 1, '[{"type":"volume","name":"state"}]'), (2, 'app', 'local', 2, '[{"type":"volume","name":"app"}]')`,
		`INSERT INTO backup_runs (id, job_id, job_name, host_id, status, target_path, sources_json) VALUES
			(1, 1, 'own', 'local', 'success', 'a', '[{"type":"volume","name":"state"}]'),
			(2, 2, 'app', 'local', 'success', 'a', '[{"type":"volume","name":"app"}]'),
			(3, 1, 'own', 'local', 'success', 'a', '[{"type":"stack","name":"reader","own_volumes":true}]')`,
	} {
		if _, err := e.db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	keeper, boss := e.login("keeper").AccessToken, e.login("boss").AccessToken
	for _, tt := range []struct {
		name, method string
		own, other   string
		ownBody      any
		otherBody    any
		invalid      bool
	}{
		{"browse", http.MethodGet, "/volumes/state/browse", "/volumes/app/browse", nil, nil, false},
		{"read a file", http.MethodGet, "/volumes/state/browse/file?path=/a", "/volumes/app/browse/file?path=/a", nil, nil, false},
		{"download a file", http.MethodGet, "/volumes/state/browse/download?path=/a", "/volumes/app/browse/download?path=/a", nil, nil, false},
		{"remove", http.MethodDelete, "/volumes/state", "/volumes/app", nil, nil, false},
		{"create a volume job", http.MethodPost, "/backups/jobs", "/backups/jobs", ownVolumeJob("volume", "state"), ownVolumeJob("volume", "app"), false},
		{"create a stack job", http.MethodPost, "/backups/jobs", "/backups/jobs", ownVolumeJob("stack", "reader"), ownVolumeJob("stack", "plain"), false},
		{"create a job for the server's own project", http.MethodPost, "/backups/jobs", "", ownVolumeJob("stack", "server"), nil, false},
		{"browse a name Docker trims", http.MethodGet, "/volumes/state%20/browse", "", nil, nil, true},
		{"remove a name Docker trims", http.MethodDelete, "/volumes/state%0A", "", nil, nil, true},
		{"point an admin's job elsewhere", http.MethodPut, "/backups/jobs/1", "", ownVolumeJob("volume", "app"), nil, false},
		{"edit a job", http.MethodPut, "/backups/jobs/1", "/backups/jobs/2", ownVolumeJob("volume", "state"), ownVolumeJob("volume", "app"), false},
		{"run a job", http.MethodPost, "/backups/jobs/1/run", "/backups/jobs/2/run", nil, nil, false},
		{"change the target of a job", http.MethodDelete, "/backups/targets/1", "/backups/targets/2", nil, nil, false},
		{"download an archive", http.MethodGet, "/backups/runs/1/archive", "/backups/runs/2/archive", nil, nil, false},
		{"download a marked stack archive", http.MethodGet, "/backups/runs/3/archive", "", nil, nil, false},
		{"read a run's log", http.MethodGet, "/backups/runs/1/log", "/backups/runs/2/log", nil, nil, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv.lists = 0
			want := http.StatusForbidden
			if tt.invalid {
				want = http.StatusBadRequest
			}
			if rr := e.do(tt.method, tt.own, keeper, tt.ownBody); rr.Code != want {
				t.Errorf("own volume: %d, want %d: %s", rr.Code, want, rr.Body)
			}
			if srv.lists > 1 {
				t.Errorf("listed the host's containers %d times", srv.lists)
			}
			if rr := e.do(tt.method, tt.own, boss, tt.ownBody); rr.Code == http.StatusForbidden || rr.Code == http.StatusServiceUnavailable {
				t.Errorf("own volume as admin: %d %s", rr.Code, rr.Body)
			}
			if tt.other == "" {
				return
			}
			if rr := e.do(tt.method, tt.other, keeper, tt.otherBody); rr.Code == http.StatusForbidden || rr.Code == http.StatusServiceUnavailable {
				t.Errorf("other volume: %d %s", rr.Code, rr.Body)
			}
		})
	}
}

// An approval doesn't outlast a change of the target by someone else, also
// when the stack doesn't name the own volume at that moment.
func TestTargetChangeEndsTheApproval(t *testing.T) {
	const approved, saved = `[{"type":"stack","name":"plain","saved_by_admin":true,"approved_own":["state"]}]`, `[{"type":"stack","name":"plain","saved_by_admin":true}]`
	for _, tt := range []struct {
		name, sources, run, user string
		change, job              int
		kept                     bool
	}{
		{"approved own volume", approved, "", "keeper", http.StatusForbidden, http.StatusForbidden, true},
		{"kept run with warnings", saved, `[{"type":"stack","name":"plain","own_volumes":true}]`, "keeper", http.StatusForbidden, http.StatusForbidden, true},
		{"nothing known", saved, "", "keeper", http.StatusOK, http.StatusOK, false},
		{"by an admin", approved, "", "boss", http.StatusOK, http.StatusOK, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e, _ := newOwnVolumeEnv(t)
			e.router.Group(func(r chi.Router) {
				r.Use(middleware.NewAuth(e.h.Auth))
				r.With(middleware.RequirePerm(rbac.PermBackupsUpdate)).Put("/targets/{id}", e.h.UpdateBackupTarget)
			})
			if _, err := e.db.Exec(`INSERT INTO backup_targets (id, name, type) VALUES (1, 't', 'local')`); err != nil {
				t.Fatal(err)
			}
			if _, err := e.db.Exec(`INSERT INTO backup_jobs (id, name, target_type, target_id, sources) VALUES (1, 'j', 'local', 1, ?)`, tt.sources); err != nil {
				t.Fatal(err)
			}
			if tt.run != "" {
				if _, err := e.db.Exec(`INSERT INTO backup_runs (id, job_id, job_name, host_id, status, target_id, target_path, sources_json) VALUES (1, 1, 'j', 'local', 'success_with_warnings', 1, 'a', ?)`, tt.run); err != nil {
					t.Fatal(err)
				}
			}
			tok := e.login(tt.user).AccessToken
			body := map[string]any{"name": "t", "type": "webdav", "config": map[string]any{"url": "https://dav.example.com"}}
			if rr := e.do(http.MethodPut, "/targets/1", tok, body); rr.Code != tt.change {
				t.Errorf("change the target: %d, want %d: %s", rr.Code, tt.change, rr.Body)
			}
			var sources string
			if err := e.db.QueryRow(`SELECT sources FROM backup_jobs WHERE id = 1`).Scan(&sources); err != nil {
				t.Fatal(err)
			}
			if want := map[bool]string{true: tt.sources, false: `[{"type":"stack","name":"plain","saved_by_admin":false}]`}[tt.kept]; sources != want {
				t.Errorf("job sources %s, want %s", sources, want)
			}
			job := ownVolumeJob("stack", "plain")
			job["target_id"] = 1
			if rr := e.do(http.MethodPut, "/backups/jobs/1", tok, job); rr.Code != tt.job {
				t.Errorf("edit the job: %d, want %d: %s", rr.Code, tt.job, rr.Body)
			}
		})
	}
}

// Trusting another host key changes where the archives go, too.
func TestHostKeyOfAJobEndsTheApproval(t *testing.T) {
	for _, target := range []any{nil, 1} {
		for user, kept := range map[string]bool{"keeper": false, "boss": true} {
			e, _ := newOwnVolumeEnv(t)
			e.router.Group(func(r chi.Router) {
				r.Use(middleware.NewAuth(e.h.Auth))
				r.With(middleware.RequirePerm(rbac.PermBackupsUpdate)).Post("/jobs/{id}/accept-host-key", e.h.AcceptBackupHostKey)
			})
			if _, err := e.db.Exec(`INSERT INTO backup_targets (id, name, type) VALUES (1, 't', 'sftp')`); err != nil {
				t.Fatal(err)
			}
			if _, err := e.db.Exec(`INSERT INTO backup_jobs (id, name, target_type, target_id, sources) VALUES (1, 'j', 'sftp', ?, '[{"type":"stack","name":"plain","saved_by_admin":true}]')`, target); err != nil {
				t.Fatal(err)
			}
			if rr := e.do(http.MethodPost, "/jobs/1/accept-host-key", e.login(user).AccessToken, nil); rr.Code != http.StatusConflict {
				t.Errorf("target %v, %s: %d: %s", target, user, rr.Code, rr.Body)
			}
			var sources string
			if err := e.db.QueryRow(`SELECT sources FROM backup_jobs WHERE id = 1`).Scan(&sources); err != nil {
				t.Fatal(err)
			}
			if got := strings.Contains(sources, `"saved_by_admin":true`); got != kept {
				t.Errorf("target %v, %s: job sources %s", target, user, sources)
			}
		}
	}
}

// A host whose containers can't be listed refuses non-admins, not admins.
func TestOwnVolumesOfUnreadableHost(t *testing.T) {
	for _, listErr := range []error{errors.New("timeout"), host.ErrNoDocker, host.ErrAgentOffline} {
		t.Run(listErr.Error(), func(t *testing.T) {
			e, srv := newOwnVolumeEnv(t)
			srv.listErr = listErr
			keeper, boss := e.login("keeper").AccessToken, e.login("boss").AccessToken
			for _, path := range []string{"/volumes/app/browse", "/volumes/app/browse/download?path=/a"} {
				if rr := e.do(http.MethodGet, path, keeper, nil); rr.Code != http.StatusServiceUnavailable {
					t.Errorf("%s: %d, want 503: %s", path, rr.Code, rr.Body)
				}
				if rr := e.do(http.MethodGet, path, boss, nil); rr.Code != http.StatusOK {
					t.Errorf("%s as admin: %d %s", path, rr.Code, rr.Body)
				}
			}
			if rr := e.do(http.MethodPost, "/backups/jobs", keeper, ownVolumeJob("volume", "app")); rr.Code != http.StatusServiceUnavailable {
				t.Errorf("create job: %d, want 503: %s", rr.Code, rr.Body)
			}
			if err := e.h.newOwnVolumeCheck().checkRestore(context.Background(), "local", "dockmesh-caddy-data"); !errors.Is(err, errOwnVolume) {
				t.Errorf("restore into a volume known by name: %v", err)
			}
			err := e.h.newOwnVolumeCheck().checkRestore(context.Background(), "local", "app")
			if err == nil || errors.Is(err, errOwnVolume) {
				t.Errorf("restore check: %v, want it refused as unknown", err)
			}
		})
	}
}

// A migration or drain copies the volumes of a stack to another host, so
// one that takes an own volume along is for admins.
func TestMigrationOfOwnVolumesNeedsAdmin(t *testing.T) {
	e, srv := newOwnVolumeEnv(t)
	e.h.Migrations = migration.NewService(e.db, e.h.Hosts, e.h.Stacks, e.h.Deployments)
	e.router.Group(func(r chi.Router) {
		r.Use(middleware.NewAuth(e.h.Auth))
		r.With(middleware.RequirePerm(rbac.PermStacksMigrate)).Post("/stacks/{name}/migrate/preflight", e.h.PreflightMigration)
		r.With(middleware.RequirePerm(rbac.PermStacksMigrate)).Post("/stacks/{name}/migrate", e.h.InitiateMigration)
	})
	const compose = "services:\n  a:\n    image: nginx\n    volumes: [data:/d]\nvolumes:\n  data:\n    name: state\n"
	if _, err := e.h.Stacks.Create("taker", compose, ""); err != nil {
		t.Fatal(err)
	}
	if err := e.h.Deployments.Set(context.Background(), "taker", "local", "deployed"); err != nil {
		t.Fatal(err)
	}
	e.role("mover", []rbac.Perm{rbac.PermStacksMigrate, rbac.PermStacksDeploy, rbac.PermStacksView}, rbac.Global)
	e.user("mover", "mover")
	mover, boss := e.login("mover").AccessToken, e.login("boss").AccessToken
	for _, path := range []string{"/migrate/preflight", "/migrate"} {
		body := map[string]any{"target_host_id": "agent-2"}
		if rr := e.do(http.MethodPost, "/stacks/taker"+path, mover, body); rr.Code != http.StatusForbidden || !strings.Contains(rr.Body.String(), migration.ErrOwnVolume.Error()) {
			t.Errorf("%s: %d %s", path, rr.Code, rr.Body)
		}
		if rr := e.do(http.MethodPost, "/stacks/taker"+path, boss, body); rr.Code == http.StatusForbidden {
			t.Errorf("%s as admin: %d %s", path, rr.Code, rr.Body)
		}
		if rr := e.do(http.MethodPost, "/stacks/plain"+path, mover, body); strings.Contains(rr.Body.String(), "own volumes") {
			t.Errorf("%s of another stack: %d %s", path, rr.Code, rr.Body)
		}
	}

	// A drain asks the same for each stack of its plan.
	check := e.h.newOwnVolumeCheck()
	if err := check.checkMigration(context.Background(), "local", "local", "taker"); !errors.Is(err, migration.ErrOwnVolume) {
		t.Errorf("stack with the server's volume: %v", err)
	}
	if err := check.checkMigration(context.Background(), "local", "local", "plain"); err != nil {
		t.Errorf("other stack: %v", err)
	}
	e.h.ownVolumeSets = func(ctx context.Context, hostID string) (host.OwnVolumes, error) {
		if hostID != "agent-2" {
			return host.OwnVolumes{}, nil
		}
		return e.h.listOwnVolumes(ctx, "local")
	}
	if err := e.h.newOwnVolumeCheck().checkMigration(context.Background(), "local", "agent-2", "reader"); !errors.Is(err, migration.ErrOwnVolume) {
		t.Errorf("external volume that is the agent's own on the target: %v", err)
	}
	e.h.ownVolumeSets = nil
	srv.listErr = errors.New("timeout")
	if err := e.h.newOwnVolumeCheck().checkMigration(context.Background(), "local", "local", "plain"); err == nil {
		t.Error("the volumes of an unreadable host passed")
	}
}

// The copies of a cluster volume are looked up on the nodes that hold them.
func TestClusterJobOverOwnVolumeNeedsAdmin(t *testing.T) {
	e := newClusterBackupEnv(t)
	e.user("boss", "admin")
	e.h.ownVolumeSets = func(_ context.Context, hostID string) (host.OwnVolumes, error) {
		if hostID != "agent-1" {
			return host.OwnVolumes{}, nil
		}
		return host.FindOwnVolumes(hostID, []container.Summary{{ID: "s", Image: host.OwnImagePrefix + "dockmesh-agent:0.6.4",
			Mounts: []container.MountPoint{{Type: mount.TypeVolume, Name: "state"}}}}), nil
	}
	cadmin, boss := e.clusterUser("cadmin", rbac.RoleHostAdmin), e.login("boss").AccessToken
	for _, path := range []string{"/backups/preview", "/backups/jobs"} {
		if rr := e.do(http.MethodPost, path, cadmin, clusterJobBody("own", "volume", "state")); rr.Code != http.StatusForbidden {
			t.Errorf("%s: %d %s", path, rr.Code, rr.Body)
		}
		if rr := e.do(http.MethodPost, path, boss, clusterJobBody("own", "volume", "state")); rr.Code >= 300 {
			t.Errorf("%s as admin: %d %s", path, rr.Code, rr.Body)
		}
		if rr := e.do(http.MethodPost, path, cadmin, clusterJobBody("app", "volume", "app_data")); rr.Code >= 300 {
			t.Errorf("%s of another volume: %d %s", path, rr.Code, rr.Body)
		}
	}
}
