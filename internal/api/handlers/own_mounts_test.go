package handlers

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/gitsource"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/migration"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/stacklock"
	"github.com/dockmesh/dockmesh/internal/stacks"
	"github.com/dockmesh/dockmesh/internal/templates"
)

const stateDir = "/var/lib/docker/volumes/state/_data"

// sharingHost is serverHost where stack "reader" and container "loose"
// mount the server's volume as well. reached lists the calls that touch a
// container or start one.
type sharingHost struct {
	*serverHost
	reached []string
}

func (h *sharingHost) reach(call string) { h.reached = append(h.reached, call) }

func (h *sharingHost) ListContainers(ctx context.Context, all bool) ([]container.Summary, error) {
	cs, err := h.serverHost.ListContainers(ctx, all)
	if err != nil {
		return nil, err
	}
	state := []container.MountPoint{{Type: mount.TypeVolume, Name: "state", Source: stateDir, Destination: "/d"}}
	cs[0].Mounts = state
	return append(cs,
		container.Summary{ID: "loose", Names: []string{"/loose"}, Image: "alpine", Mounts: state},
		container.Summary{ID: "bound", Names: []string{"/bound"}, Image: "alpine", Mounts: []container.MountPoint{{Type: mount.TypeBind, Source: stateDir, Destination: "/d"}}},
		container.Summary{ID: "aliased", Names: []string{"/aliased"}, Image: "alpine", Mounts: []container.MountPoint{{Type: mount.TypeVolume, Name: "alias", Destination: "/d"}}},
		container.Summary{ID: "reader-a", Names: []string{"/reader-a-1"}, Image: "nginx", Mounts: state, Labels: map[string]string{compose.LabelProject: "reader", compose.LabelService: "a"}},
		container.Summary{ID: "wild-a", Names: []string{"/wild-a-1"}, Image: "nginx", Mounts: state, Labels: map[string]string{compose.LabelProject: "wild", compose.LabelService: "a"}},
		container.Summary{ID: "tame-wild-a", Names: []string{"/tame-wild-a-1"}, Image: "nginx", Mounts: state, Labels: map[string]string{compose.LabelProject: "tame-wild", compose.LabelService: "a"}},
		container.Summary{ID: "tame-a", Names: []string{"/tame-a-1"}, Image: "nginx", Labels: map[string]string{compose.LabelProject: "tame", compose.LabelService: "a"}},
	), nil
}

func (h *sharingHost) InspectContainer(ctx context.Context, id string) (container.InspectResponse, error) {
	cs, err := h.ListContainers(ctx, true)
	if err != nil {
		return container.InspectResponse{}, err
	}
	for _, c := range cs {
		if c.ID == id {
			return container.InspectResponse{ID: id, Name: "/" + id, Mounts: c.Mounts, HostConfig: &container.HostConfig{},
				Config: &container.Config{Image: c.Image, Labels: c.Labels}}, nil
		}
	}
	return container.InspectResponse{}, stacks.ErrNotFound
}

func (h *sharingHost) ContainerBrowseEntries(context.Context, string, string) ([]host.VolumeEntry, error) {
	h.reach("browse")
	return nil, nil
}
func (h *sharingHost) ContainerReadFile(context.Context, string, string, int64) (*host.VolumeFileResult, error) {
	h.reach("read")
	return &host.VolumeFileResult{}, nil
}
func (h *sharingHost) ContainerDownloadFile(context.Context, string, string) (io.ReadCloser, string, int64, error) {
	h.reach("download")
	return io.NopCloser(strings.NewReader("x")), "x", 1, nil
}
func (h *sharingHost) ContainerWriteFile(context.Context, string, string, []byte, int64) error {
	h.reach("write")
	return nil
}
func (h *sharingHost) ContainerDeleteFile(context.Context, string, string) error {
	h.reach("delete")
	return nil
}
func (h *sharingHost) DeployStack(context.Context, string, string, string) (*compose.DeployResult, error) {
	h.reach("deploy")
	return &compose.DeployResult{}, nil
}
func (h *sharingHost) CheckScale(context.Context, string, string, string, string) (*compose.ScaleCheck, error) {
	return &compose.ScaleCheck{}, nil
}
func (h *sharingHost) ScaleService(context.Context, string, string, string, string, int) (*compose.ScaleResult, error) {
	h.reach("scale")
	return &compose.ScaleResult{}, nil
}
func (h *sharingHost) RollingReplace(context.Context, string, string, string, string, compose.RollingOptions) (*compose.RollingResult, error) {
	h.reach("roll")
	return &compose.RollingResult{}, nil
}
func (*sharingHost) StackStatus(context.Context, string) ([]compose.StatusEntry, error) {
	return nil, nil
}

type ownMountEnv struct {
	*authzEnv
	host      *sharingHost
	dev, boss string
}

func newOwnMountEnv(t *testing.T) *ownMountEnv {
	t.Helper()
	e, srv := newOwnVolumeEnv(t)
	h := &sharingHost{serverHost: srv}
	e.h.Hosts = host.NewFixedRegistry(h)
	e.h.StackLocks = stacklock.New()
	e.h.DeployHistory = stacks.NewHistoryStore(e.db)
	e.h.Dependencies = stacks.NewDependencyStore(e.db)
	e.h.Templates = templates.New(e.db)
	e.h.GitSource = gitsource.New(e.db, nil, e.h.Stacks, t.TempDir(), nil)
	e.router = chi.NewRouter()
	e.router.Group(func(r chi.Router) {
		r.Use(middleware.NewAuth(e.h.Auth))
		r.Post("/ws/ticket", e.h.WSTicket)
		r.Get("/containers/{id}/files", e.h.BrowseContainerFiles)
		r.Get("/containers/{id}/files/content", e.h.ReadContainerFile)
		r.Get("/containers/{id}/files/download", e.h.DownloadContainerFile)
		r.Post("/containers/{id}/files", e.h.WriteContainerFile)
		r.Delete("/containers/{id}/files", e.h.DeleteContainerFile)
		r.Group(func(r chi.Router) {
			r.Use(e.h.StackScope)
			r.With(middleware.RequirePerm(rbac.PermStacksCreate)).Post("/stacks", e.h.CreateStack)
			r.With(middleware.RequirePerm(rbac.PermStacksCreate)).Post("/stacks/from-git", e.h.CreateStackFromGit)
			r.With(middleware.RequirePerm(rbac.PermStacksUpdate)).Put("/stacks/{name}", e.h.UpdateStack)
			r.With(middleware.RequirePerm(rbac.PermStacksUpdate)).Post("/stacks/{name}/recover", e.h.RecoverStack)
			r.With(middleware.RequirePerm(rbac.PermStacksUpdate)).Post("/stacks/{name}/env-import", e.h.ImportStackEnv)
			r.With(middleware.RequirePerm(rbac.PermStacksAdopt)).Post("/stacks/adopt", e.h.AdoptStack)
			r.With(middleware.RequirePerm(rbac.PermStacksGit)).Post("/stacks/{name}/git", e.h.ConfigureGitSource)
			r.With(middleware.RequirePerm(rbac.PermStacksDeploy)).Post("/templates/{id}/deploy", e.h.DeployTemplate)
			r.With(middleware.RequirePerm(rbac.PermStacksDeploy)).Post("/stacks/{name}/deploy", e.h.DeployStack)
			r.With(middleware.RequirePerm(rbac.PermStacksDeploy)).Post("/stacks/{name}/deployments/{id}/rollback", e.h.RollbackToDeployment)
			r.With(middleware.RequirePerm(rbac.PermStacksDeploy)).Post("/stacks/{name}/services/{service}/scale", e.h.ScaleService)
			r.With(middleware.RequirePerm(rbac.PermStacksDeploy)).Post("/stacks/{name}/services/{service}/rolling-update", e.h.RollingUpdateService)
		})
	})
	e.router.Get("/ws/exec/{id}", e.h.WSExec)
	e.role("dev", []rbac.Perm{rbac.PermContainersView, rbac.PermContainersFiles, rbac.PermContainersExec,
		rbac.PermStacksView, rbac.PermStacksCreate, rbac.PermStacksUpdate, rbac.PermStacksDeploy, rbac.PermStacksAdopt, rbac.PermStacksGit}, rbac.Global)
	e.user("dev", "dev")
	return &ownMountEnv{authzEnv: e, host: h, dev: e.login("dev").AccessToken, boss: e.login("boss").AccessToken}
}

// refused checks that the call ends with 403, names the volume and never
// reaches the host.
func (e *ownMountEnv) refused(t *testing.T, method, path string, body any) {
	t.Helper()
	e.host.reached = nil
	rr := e.do(method, path, e.dev, body)
	if rr.Code != http.StatusForbidden || !strings.Contains(rr.Body.String(), "volume state") {
		t.Errorf("%s %s: %d, want 403 naming the volume: %s", method, path, rr.Code, rr.Body)
	}
	if len(e.host.reached) != 0 {
		t.Errorf("%s %s reached the host: %v", method, path, e.host.reached)
	}
}

func (e *ownMountEnv) allowed(t *testing.T, user, method, path string, body any, reach string) {
	t.Helper()
	e.host.reached = nil
	rr := e.do(method, path, user, body)
	if rr.Code >= 300 {
		t.Errorf("%s %s: %d: %s", method, path, rr.Code, rr.Body)
	}
	if got := strings.Join(e.host.reached, ","); got != reach {
		t.Errorf("%s %s reached %q, want %q", method, path, got, reach)
	}
}

// The files of any container that mounts an own volume are for admins.
func TestFilesOfContainersWithOwnVolume(t *testing.T) {
	e := newOwnMountEnv(t)
	write := map[string]string{"path": "/d/x", "content": "eA=="}
	for _, tt := range []struct {
		method, path, reach string
		body                any
	}{
		{http.MethodGet, "/files?path=/d", "browse", nil},
		{http.MethodGet, "/files/content?path=/d/x", "read", nil},
		{http.MethodGet, "/files/download?path=/d/x", "download", nil},
		{http.MethodPost, "/files", "write", write},
		{http.MethodDelete, "/files?path=/d/x", "delete", nil},
	} {
		for _, id := range []string{"loose", "bound", "aliased", "reader-a"} {
			e.refused(t, tt.method, "/containers/"+id+tt.path, tt.body)
			e.allowed(t, e.boss, tt.method, "/containers/"+id+tt.path, tt.body, tt.reach)
		}
		e.allowed(t, e.dev, tt.method, "/containers/a"+tt.path, tt.body, tt.reach)
	}
}

func TestTerminalOfContainersWithOwnVolume(t *testing.T) {
	e := newOwnMountEnv(t)
	for _, tt := range []struct {
		user, id string
		refused  bool
	}{
		{e.dev, "loose", true},
		{e.dev, "loose?cmd=/bin/cat", true},
		{e.dev, "bound", true},
		{e.dev, "a", false},
		{e.boss, "loose", false},
	} {
		sep := "?"
		if strings.Contains(tt.id, "?") {
			sep = "&"
		}
		rr := httptest.NewRecorder()
		e.router.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/ws/exec/"+tt.id+sep+"ticket="+e.ticket(tt.user, string(rbac.PermContainersExec)), nil))
		if got := rr.Code == http.StatusForbidden; got != tt.refused {
			t.Errorf("%s: %d, want refused %v: %s", tt.id, rr.Code, tt.refused, rr.Body)
		}
	}
}

const mountsPlain = "services:\n  a:\n    image: nginx\n    volumes: [data:/d]\nvolumes:\n  data: {}\n"

// ownMountFiles are the ways a stack file can mount the volume state.
var ownMountFiles = map[string]string{
	"external":        "services:\n  a:\n    image: nginx\n    volumes: [state:/d:ro]\nvolumes:\n  state:\n    external: true\n",
	"another key":     "services:\n  a:\n    image: nginx\n    volumes: [data:/d]\nvolumes:\n  data:\n    name: state\n",
	"from a variable": "services:\n  a:\n    image: nginx\n    volumes: [data:/d]\nvolumes:\n  data:\n    name: ${V:-state}\n",
	"its directory":   "services:\n  a:\n    image: nginx\n    volumes: [\"" + stateDir + ":/d\"]\n",
	"driver options":  "services:\n  a:\n    image: nginx\n    volumes: [data:/d]\nvolumes:\n  data:\n    driver_opts: {type: none, o: bind, device: " + stateDir + "}\n",
	"relative device": "services:\n  a:\n    image: nginx\n    volumes: [data:/d]\nvolumes:\n  data:\n    driver_opts: {type: none, o: \"bind,rw\", device: " + stateDir[1:] + "}\n",
	"overlay":         "services:\n  a:\n    image: nginx\n    volumes: [data:/d]\nvolumes:\n  data:\n    driver_opts: {type: overlay, device: overlay, o: \"lowerdir=" + stateDir + ":/srv\"}\n",
	"an alias":        "services:\n  a:\n    image: nginx\n    volumes: [alias:/d]\nvolumes:\n  alias: {external: true}\n",
	"volumes_from":    "services:\n  a:\n    image: nginx\n    volumes_from: [\"container:loose\"]\n",
	"a config file":   "services:\n  a:\n    image: nginx\n    configs: [key]\nconfigs:\n  key:\n    file: " + stateDir + "/secret.key\n",
}

// A stack that mounts an own volume can't be stored or run by a non-admin.
func TestStacksWithOwnVolumeNeedAdmin(t *testing.T) {
	for name, file := range ownMountFiles {
		t.Run(name, func(t *testing.T) {
			e := newOwnMountEnv(t)
			tpl, err := e.h.Templates.Create(context.Background(), templates.Input{Slug: "own", Name: "Own", Compose: file})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := e.h.Stacks.Create("stored", file, ""); err != nil {
				t.Fatal(err)
			}
			if err := e.h.Deployments.Set(context.Background(), "stored", "local", "deployed"); err != nil {
				t.Fatal(err)
			}
			id, err := e.h.DeployHistory.Record(context.Background(), "plain", "local", file, "", "", nil)
			if err != nil {
				t.Fatal(err)
			}
			create := map[string]any{"name": "fresh", "compose": file, "host_id": "local"}
			e.refused(t, http.MethodPost, "/stacks", create)
			if e.h.Stacks.DirExists("fresh") {
				t.Error("the refused stack is on disk")
			}
			e.refused(t, http.MethodPut, "/stacks/plain", map[string]any{"compose": file})
			if d, err := e.h.Stacks.Get("plain"); err != nil || d.Compose == file {
				t.Errorf("the refused file is stored (%v)", err)
			}
			e.refused(t, http.MethodPost, "/stacks/adopt", map[string]any{"name": "tame", "host_id": "local", "compose": file})
			e.refused(t, http.MethodPost, "/stacks/stored/deploy", nil)
			e.refused(t, http.MethodPost, "/stacks/stored/services/a/scale", map[string]any{"replicas": 2})
			e.refused(t, http.MethodPost, "/stacks/stored/services/a/rolling-update", map[string]any{})
			tplPath := "/templates/" + strconv.FormatInt(tpl.ID, 10) + "/deploy"
			e.refused(t, http.MethodPost, tplPath, map[string]any{"stack_name": "fromtpl", "host_id": "local"})
			if e.h.Stacks.DirExists("fromtpl") {
				t.Error("the refused template is on disk")
			}
			back := "/stacks/plain/deployments/" + strconv.FormatInt(id, 10) + "/rollback"
			e.refused(t, http.MethodPost, back, nil)

			if err := e.h.Dependencies.Set(context.Background(), "plain", []string{"stored"}); err != nil {
				t.Fatal(err)
			}
			e.refused(t, http.MethodPost, "/stacks/plain/deploy", nil)
			if err := e.h.Dependencies.Set(context.Background(), "plain", nil); err != nil {
				t.Fatal(err)
			}

			e.allowed(t, e.boss, http.MethodPost, "/stacks", create, "")
			e.allowed(t, e.boss, http.MethodPost, "/stacks/stored/deploy", nil, "deploy")
			e.allowed(t, e.boss, http.MethodPost, "/stacks/stored/services/a/scale", map[string]any{"replicas": 2}, "scale")
			e.allowed(t, e.boss, http.MethodPost, tplPath, map[string]any{"stack_name": "fromtpl", "host_id": "local"}, "deploy")
			e.allowed(t, e.boss, http.MethodPost, back, nil, "deploy")
		})
	}
}

// Stacks with volumes of their own go on as before.
func TestStacksWithoutOwnVolumeUnaffected(t *testing.T) {
	e := newOwnMountEnv(t)
	id, err := e.h.DeployHistory.Record(context.Background(), "plain", "local", mountsPlain, "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	e.allowed(t, e.dev, http.MethodPost, "/stacks", map[string]any{"name": "fresh", "compose": mountsPlain, "host_id": "local"}, "")
	e.allowed(t, e.dev, http.MethodPut, "/stacks/plain", map[string]any{"compose": mountsPlain + "# edited\n"}, "")
	e.allowed(t, e.dev, http.MethodPost, "/stacks/plain/deploy", nil, "deploy")
	e.allowed(t, e.dev, http.MethodPost, "/stacks/plain/services/a/scale", map[string]any{"replicas": 2}, "scale")
	e.allowed(t, e.dev, http.MethodPost, "/stacks/plain/services/a/rolling-update", map[string]any{}, "roll")
	e.allowed(t, e.dev, http.MethodPost, "/stacks/plain/deployments/"+strconv.FormatInt(id, 10)+"/rollback", nil, "deploy")
}

// What containers mount counts as well as what a new file says.
func TestTakingOverContainersWithOwnVolume(t *testing.T) {
	e := newOwnMountEnv(t)
	e.refused(t, http.MethodPost, "/stacks/adopt", map[string]any{"name": "wild", "host_id": "local", "compose": "services:\n  a:\n    image: nginx\n"})
	if err := e.h.Deployments.Set(context.Background(), "wild", "local", "deployed"); err != nil {
		t.Fatal(err)
	}
	e.refused(t, http.MethodPost, "/stacks/wild/recover", nil)
	// The containers of a deleted stack are still there.
	e.refused(t, http.MethodPost, "/stacks/from-git", map[string]any{"name": "tame-wild", "host_id": "local", "git": map[string]any{"repo_url": "https://git.example.com/x.git", "branch": "main", "auto_deploy": true}})
	e.refused(t, http.MethodPost, "/stacks/reader/git", map[string]any{"repo_url": "https://git.example.com/x.git", "branch": "main"})
}

// A variable can turn an ordinary volume into an own one.
func TestEnvThatNamesOwnVolumeNeedsAdmin(t *testing.T) {
	e := newOwnMountEnv(t)
	const file = "services:\n  a:\n    image: nginx\n    volumes: [data:/d]\nvolumes:\n  data:\n    name: ${VOL}\n"
	if _, err := e.h.Stacks.Create("var", file, "VOL=app\n"); err != nil {
		t.Fatal(err)
	}
	if err := e.h.Deployments.Set(context.Background(), "var", "local", "deployed"); err != nil {
		t.Fatal(err)
	}
	e.refused(t, http.MethodPut, "/stacks/var", map[string]any{"compose": file, "env": "VOL=state\n"})
	e.refused(t, http.MethodPost, "/stacks/var/env-import", map[string]any{"content": "VOL=state\n", "apply": true, "replace": []string{"VOL"}})
	e.allowed(t, e.dev, http.MethodPost, "/stacks/var/deploy", nil, "deploy")
}

// While the containers of a host can't be listed, a non-admin deploys
// nothing that mounts something.
func TestUnlistableHostRefusesMounts(t *testing.T) {
	e := newOwnMountEnv(t)
	if _, err := e.h.Stacks.Create("bare", "services:\n  a:\n    image: nginx\n", ""); err != nil {
		t.Fatal(err)
	}
	if err := e.h.Deployments.Set(context.Background(), "bare", "local", "deployed"); err != nil {
		t.Fatal(err)
	}
	e.h.ownVolumeSets = func(context.Context, string) (host.OwnVolumes, error) { return host.OwnVolumes{}, io.ErrUnexpectedEOF }
	if rr := e.do(http.MethodPost, "/stacks/plain/deploy", e.dev, nil); rr.Code != http.StatusServiceUnavailable {
		t.Errorf("deploy: %d %s", rr.Code, rr.Body)
	}
	if rr := e.do(http.MethodPut, "/stacks/plain", e.dev, map[string]any{"compose": ownMountFiles["external"]}); rr.Code != http.StatusServiceUnavailable {
		t.Errorf("save with a volume from elsewhere: %d %s", rr.Code, rr.Body)
	}
	e.allowed(t, e.dev, http.MethodPut, "/stacks/plain", map[string]any{"compose": mountsPlain + "# x\n"}, "")
	e.allowed(t, e.dev, http.MethodPost, "/stacks/bare/deploy", nil, "deploy")
	e.allowed(t, e.boss, http.MethodPost, "/stacks/plain/deploy", nil, "deploy")
	e.allowed(t, e.dev, http.MethodPost, "/stacks", map[string]any{"name": "nowhere", "compose": ownMountFiles["external"]}, "")

	git := map[string]any{"repo_url": "https://127.0.0.1:1/x.git", "branch": "main"}
	if rr := e.do(http.MethodPost, "/stacks/from-git", e.dev, map[string]any{"name": "fresh", "host_id": "local", "git": git}); rr.Code != http.StatusServiceUnavailable {
		t.Errorf("new stack from git: %d: %s", rr.Code, rr.Body)
	}
	if rr := e.do(http.MethodPost, "/stacks/plain/git", e.dev, git); rr.Code != http.StatusServiceUnavailable {
		t.Errorf("git source of a stack that runs there: %d: %s", rr.Code, rr.Body)
	}
}

// Rolling a migration back runs the files of today on the source.
func TestMigrationRollbackOntoOwnVolumeNeedsAdmin(t *testing.T) {
	e := newOwnMountEnv(t)
	e.h.Migrations = migration.NewService(e.db, e.h.Hosts, e.h.Stacks, e.h.Deployments)
	e.h.Migrations.SetLocks(e.h.StackLocks)
	e.router.With(middleware.NewAuth(e.h.Auth)).Post("/stacks/{name}/migrate/{id}/rollback", e.h.RollbackMigration)
	if _, err := e.h.Stacks.Create("moved", ownMountFiles["external"], ""); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := e.h.Migrations.Store().Create(context.Background(), &migration.Migration{ID: "m1", StackName: "moved",
		SourceHostID: "local", TargetHostID: "agent-1", Status: migration.StatusCompleted, StartedAt: &now, InitiatedBy: "boss"}); err != nil {
		t.Fatal(err)
	}
	e.refused(t, http.MethodPost, "/stacks/moved/migrate/m1/rollback", nil)
	if m, err := e.h.Migrations.Store().Get(context.Background(), "m1"); err != nil || m.Status != migration.StatusCompleted {
		t.Errorf("migration %+v, %v", m, err)
	}
}

// ownOnWorker makes "state" the volume of an agent on the cluster's worker.
func ownOnWorker(e *swarmDeployEnv) {
	e.h.ownVolumeSets = func(_ context.Context, hostID string) (host.OwnVolumes, error) {
		if hostID != "a1" {
			return host.OwnVolumes{}, nil
		}
		return host.FindOwnVolumes(hostID, []container.Summary{{ID: "s", Image: host.OwnImagePrefix + "dockmesh-agent:1",
			Mounts: []container.MountPoint{{Type: mount.TypeVolume, Name: "state", Source: stateDir}}}}), nil
	}
}

// A task can land on any node, so one node's own volume is enough.
func TestSwarmDeployWithOwnVolumeNeedsAdmin(t *testing.T) {
	e := newSwarmDeployEnv(t)
	ownOnWorker(e)
	e.role("dep", []rbac.Perm{rbac.PermStacksView, rbac.PermStacksDeploy}, rbac.Global)
	e.user("u-dep", "dep")
	for name, tt := range map[string]struct {
		file string
		own  bool
	}{
		"plain": {mountsPlain, false},
		"named": {ownMountFiles["another key"], true},
		"bound": {ownMountFiles["its directory"], true},
	} {
		if _, err := e.mgr.Create(name, tt.file, ""); err != nil {
			t.Fatal(err)
		}
		hash := e.planHash(t, name)
		before := len(e.fake.deploys)
		code, _, body := e.deploy("u-dep", name, hash)
		if tt.own != (code == http.StatusForbidden && strings.Contains(body, "volume state")) || tt.own == (len(e.fake.deploys) > before) {
			t.Errorf("%s: %d, %d deploys: %s", name, code, len(e.fake.deploys)-before, body)
		}
		if tt.own {
			if code, _, body := e.deploy("root", name, hash); code != http.StatusOK {
				t.Errorf("%s as admin: %d: %s", name, code, body)
			}
		}
	}
}

func TestSwarmRollbackToOwnVolumeNeedsAdmin(t *testing.T) {
	e, f := newServiceEnv(t)
	ownOnWorker(e)
	f.setState("paused")
	e.role("op-c1", []rbac.Perm{rbac.PermStacksView, rbac.PermStacksOperate}, rbac.Scope{Type: rbac.ScopeCluster, Host: "c1"})
	e.user("u-op", "op-c1")
	full := make([]agents.SwarmMount, agents.MaxListItems)
	for _, tt := range []struct {
		name     string
		previous *[]agents.SwarmMount
		want     int
	}{
		{"ordinary volume", &[]agents.SwarmMount{{Type: "volume", Source: "app"}}, http.StatusOK},
		{"own volume", &[]agents.SwarmMount{{Type: "volume", Source: "state"}}, http.StatusForbidden},
		{"its directory", &[]agents.SwarmMount{{Type: "bind", Source: stateDir}}, http.StatusForbidden},
		{"driver options with its directory", &[]agents.SwarmMount{{Type: "volume", Source: "x", HostPaths: []string{stateDir}}}, http.StatusForbidden},
		{"an agent that doesn't tell", nil, http.StatusConflict},
		{"a list that may be cut off", &full, http.StatusConflict},
	} {
		f.previous = tt.previous
		before := len(f.actions)
		code, body := e.serviceAction("u-op", "web", "rollback")
		if code != tt.want || (len(f.actions) > before) != (tt.want == http.StatusOK) {
			t.Errorf("%s: %d, want %d: %s", tt.name, code, tt.want, body)
		}
		if code, body := e.serviceAction("root", "web", "rollback"); code != http.StatusOK {
			t.Errorf("%s as admin: %d: %s", tt.name, code, body)
		}
	}
}

func TestSwarmAdoptWithOwnVolumeNeedsAdmin(t *testing.T) {
	e, f := newAdoptEnv(t)
	ownOnWorker(e)
	f.services[0].Spec.TaskTemplate.ContainerSpec.Mounts = []mount.Mount{{Type: mount.TypeVolume, Source: "state", Target: "/d"}}
	e.role("adopt-c1", []rbac.Perm{rbac.PermStacksView, rbac.PermStacksAdopt, rbac.PermContainersEnv}, rbac.Scope{Type: rbac.ScopeCluster, Host: "c1"})
	e.user("u-adopt", "adopt-c1")
	_, p, body := e.adoptPreview(t, "u-adopt", "shop")
	if p.PlanHash == "" {
		t.Fatalf("preview: %s", body)
	}
	if code, body := e.adoptShop("u-adopt", p.PlanHash); code != http.StatusForbidden || !strings.Contains(body, "volume state") {
		t.Errorf("adopt: %d: %s", code, body)
	}
	if e.mgr.DirExists("shop") {
		t.Error("the refused stack is on disk")
	}
	if code, body := e.adoptShop("root", p.PlanHash); code != http.StatusCreated {
		t.Errorf("adopt as admin: %d: %s", code, body)
	}
}

// Scaling starts tasks on more nodes, each with that node's own volume.
func TestSwarmScaleWithOwnVolumeNeedsAdmin(t *testing.T) {
	e, f := newServiceEnv(t)
	ownOnWorker(e)
	e.role("dep", []rbac.Perm{rbac.PermStacksView, rbac.PermStacksDeploy}, rbac.Global)
	e.user("u-dep", "dep")
	scale := func(user, stack, service string, want int) {
		t.Helper()
		rr := e.do(http.MethodPost, "/api/v1/stacks/"+stack+"/services/"+service+"/scale", e.login(user).AccessToken, map[string]any{"replicas": 3})
		if rr.Code != want {
			t.Errorf("%s scales %s: %d, want %d: %s", user, stack, rr.Code, want, rr.Body)
		}
	}
	scale("u-dep", "web", "web", http.StatusOK)
	// The file no longer mounts it, the running service still does.
	f.mounts = []agents.SwarmMount{{Type: "volume", Source: "state", Target: "/d"}}
	scale("u-dep", "web", "web", http.StatusForbidden)
	f.mounts = nil
	if _, err := e.mgr.Create("named", ownMountFiles["another key"], ""); err != nil {
		t.Fatal(err)
	}
	if code, _, body := e.deploy("root", "named", e.planHash(t, "named")); code != http.StatusOK {
		t.Fatalf("deploy: %d: %s", code, body)
	}
	scale("u-dep", "named", "a", http.StatusForbidden)
	scale("root", "named", "a", http.StatusOK)
}

// A node that is down stops only stacks that mount something from outside.
func TestSwarmDeployWithOfflineMember(t *testing.T) {
	e := newSwarmDeployEnv(t)
	e.h.ownVolumeSets = func(_ context.Context, hostID string) (host.OwnVolumes, error) {
		if hostID == "a1" {
			return host.OwnVolumes{}, host.ErrAgentOffline
		}
		return host.OwnVolumes{}, nil
	}
	e.role("dep", []rbac.Perm{rbac.PermStacksView, rbac.PermStacksDeploy}, rbac.Global)
	e.user("u-dep", "dep")
	for name, tt := range map[string]struct {
		file string
		want int
	}{
		"plain":  {mountsPlain, http.StatusOK},
		"shared": {ownMountFiles["another key"], http.StatusServiceUnavailable},
	} {
		if _, err := e.mgr.Create(name, tt.file, ""); err != nil {
			t.Fatal(err)
		}
		if code, _, body := e.deploy("u-dep", name, e.planHash(t, name)); code != tt.want {
			t.Errorf("%s: %d, want %d: %s", name, code, tt.want, body)
		}
	}
}

// An image update or rollback rebuilds a stack's container from the file
// on disk, which a git sync may have changed since the last deploy.
func TestRebuildFromFilesWithOwnVolumeNeedsAdmin(t *testing.T) {
	e := newOwnMountEnv(t)
	if _, err := e.h.Stacks.Create("synced", "services:\n  web:\n    image: x\n    volumes: [state:/d]\nvolumes:\n  state: {name: state, external: true}\n", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := e.h.Stacks.Create("harmless", "services:\n  web:\n    image: x\n    volumes: [data:/d]\nvolumes:\n  data: {}\n", ""); err != nil {
		t.Fatal(err)
	}
	e.router.With(middleware.NewAuth(e.h.Auth)).Post("/rebuild/{name}", func(w http.ResponseWriter, r *http.Request) {
		_, _ = e.h.allowRebuildFromFiles(w, r, chi.URLParam(r, "name"))
	})
	e.refused(t, http.MethodPost, "/rebuild/synced", nil)
	e.allowed(t, e.boss, http.MethodPost, "/rebuild/synced", nil, "")
	e.allowed(t, e.dev, http.MethodPost, "/rebuild/harmless", nil, "")
}
