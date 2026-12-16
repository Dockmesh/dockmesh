package compose

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	composetypes "github.com/compose-spec/compose-go/v2/types"
	"github.com/dockmesh/dockmesh/internal/docker"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"
)

type fakeContainer struct {
	id, name string
	labels   map[string]string
	env      []string
	restart  string
	mounts   []container.MountPoint
	// asked are the mounts of the create request.
	asked   []mount.Mount
	started bool
}

// fakeDaemon answers the container calls a deploy makes, enough to watch
// which replicas it removes and creates.
type fakeDaemon struct {
	mu      sync.Mutex
	next    int
	byID    map[string]*fakeContainer
	removed []string
	// imageVolumes are the VOLUME paths of every image.
	imageVolumes map[string]struct{}
	// noImage answers image inspects with not found, refuse every create
	// with an error.
	noImage, refuse bool
	// keep is a container that can't be removed.
	keep string
	// onStop runs when a container is stopped.
	onStop func()
}

func newFakeDaemon() *fakeDaemon { return &fakeDaemon{byID: map[string]*fakeContainer{}} }

func (d *fakeDaemon) add(name string, labels map[string]string, env ...string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.next++
	id := fmt.Sprintf("%064d", d.next)
	d.byID[id] = &fakeContainer{id: id, name: name, labels: labels, env: env}
}

func (d *fakeDaemon) find(ref string) *fakeContainer {
	if c, ok := d.byID[ref]; ok {
		return c
	}
	for _, c := range d.byID {
		if c.name == ref {
			return c
		}
	}
	return nil
}

func (d *fakeDaemon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	path := r.URL.Path
	if i := strings.Index(path, "/containers/"); i >= 0 {
		path = path[i+len("/containers/"):]
	}
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodGet && strings.Contains(path, "/images/"):
		if d.noImage {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"no such image"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"Id": "sha256:1", "Config": map[string]any{"Volumes": d.imageVolumes}})
	case r.Method == http.MethodGet && path == "json":
		out := []map[string]any{}
		for _, c := range d.byID {
			out = append(out, map[string]any{"Id": c.id, "Names": []string{"/" + c.name}, "Labels": c.labels, "State": "running", "Mounts": c.mounts})
		}
		_ = json.NewEncoder(w).Encode(out)
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/rename"):
		name := r.URL.Query().Get("name")
		if d.find(name) != nil {
			http.Error(w, `{"message":"name in use"}`, http.StatusConflict)
			return
		}
		d.find(strings.TrimSuffix(path, "/rename")).name = name
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPost && path == "create" && d.refuse:
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"message":"invalid option"}`))
	case r.Method == http.MethodPost && path == "create":
		var body struct {
			Env        []string
			Labels     map[string]string
			HostConfig struct {
				RestartPolicy struct{ Name string }
				Mounts        []mount.Mount
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		name := r.URL.Query().Get("name")
		if d.find(name) != nil {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"message":"name in use"}`))
			return
		}
		d.next++
		id := fmt.Sprintf("%064d", d.next)
		d.byID[id] = &fakeContainer{id: id, name: name, labels: body.Labels, env: body.Env, restart: body.HostConfig.RestartPolicy.Name, asked: body.HostConfig.Mounts}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"Id":"` + id + `"}`))
	case r.Method == http.MethodDelete:
		c := d.find(path)
		if c == nil {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"no such container"}`))
			return
		}
		if c.id == d.keep {
			http.Error(w, `{"message":"device or resource busy"}`, http.StatusInternalServerError)
			return
		}
		d.removed = append(d.removed, c.name)
		delete(d.byID, c.id)
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/start"):
		if c := d.find(strings.TrimSuffix(path, "/start")); c != nil {
			c.started = true
		}
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/stop"):
		if d.onStop != nil {
			d.onStop()
		}
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodGet && strings.HasSuffix(path, "/json"):
		c := d.find(strings.TrimSuffix(path, "/json"))
		if c == nil {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"no such container"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Id": c.id, "Name": "/" + c.name,
			"State":  map[string]any{"Running": true, "Status": "running", "Health": map[string]any{"Status": "healthy"}},
			"Config": map[string]any{"Labels": c.labels, "Env": c.env},
			"Mounts": c.mounts,
		})
	default:
		http.NotFound(w, r)
	}
}

// replicas returns name → env of every container of service web.
func (d *fakeDaemon) replicas() map[string][]string {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := map[string][]string{}
	for _, c := range d.byID {
		if c.labels[LabelService] == "web" {
			out[c.name] = c.env
		}
	}
	return out
}

func fakeClient(t *testing.T, h http.Handler) *client.Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	cli, err := client.New(client.WithHost("tcp://"+strings.TrimPrefix(srv.URL, "http://")), client.WithAPIVersion("1.47"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	return cli
}

func TestDeployRenewsEveryReplica(t *testing.T) {
	webLabels := map[string]string{LabelProject: "demo", LabelService: "web"}
	tests := []struct {
		name          string
		existing      []string
		containerName string
		want          []string
		wantRemoved   []string
	}{
		{name: "three replicas", existing: []string{"demo-web-1", "demo-web-2", "demo-web-3"},
			want: []string{"demo-web-1", "demo-web-2", "demo-web-3"}, wantRemoved: []string{"demo-web-1", "demo-web-2", "demo-web-3"}},
		{name: "first deploy", want: []string{"demo-web-1"}},
		{name: "gap in the numbers", existing: []string{"demo-web-1", "demo-web-3"},
			want: []string{"demo-web-1", "demo-web-2"}, wantRemoved: []string{"demo-web-1", "demo-web-3"}},
		{name: "container_name", existing: []string{"web"}, containerName: "web",
			want: []string{"web"}, wantRemoved: []string{"web"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := newFakeDaemon()
			for _, n := range tt.existing {
				d.add(n, webLabels, "VERSION=old")
			}
			d.add("demo-db-1", map[string]string{LabelProject: "demo", LabelService: "db"}, "VERSION=old")
			cli := fakeClient(t, d)
			proj := &composetypes.Project{Name: "demo", Services: composetypes.Services{}}
			svc := composetypes.ServiceConfig{
				Name: "web", Image: "web:2", ContainerName: tt.containerName,
				Environment: composetypes.MappingWithEquals{"VERSION": strp("new")},
				HealthCheck: &composetypes.HealthCheckConfig{Test: []string{"CMD", "true"}},
			}
			proj.Services["web"] = svc

			res, err := (&Service{}).deployService(context.Background(), cli, proj, svc, nil, 1)
			if err != nil {
				t.Fatal(err)
			}
			got := d.replicas()
			names := make([]string, 0, len(got))
			for n, env := range got {
				names = append(names, n)
				if !slices.Equal(env, []string{"VERSION=new"}) {
					t.Errorf("%s env = %v, want the new config", n, env)
				}
			}
			slices.Sort(names)
			if !slices.Equal(names, tt.want) {
				t.Errorf("replicas = %v, want %v", names, tt.want)
			}
			if !slices.Equal(d.removed, tt.wantRemoved) {
				t.Errorf("removed = %v, want %v", d.removed, tt.wantRemoved)
			}
			if d.find("demo-db-1") == nil {
				t.Error("container of another service removed")
			}
			if first := d.find(tt.want[0]); res.ContainerID != first.id {
				t.Errorf("result container = %s, want the first replica", res.ContainerID)
			}
			for _, n := range tt.want[1:] {
				if r := d.find(n).restart; r != "unless-stopped" {
					t.Errorf("%s restart policy = %q, want unless-stopped", n, r)
				}
			}
		})
	}
}

func TestIgnoredReplicas(t *testing.T) {
	one, three := 1, 3
	proj := &composetypes.Project{Services: composetypes.Services{
		"api":  {Name: "api", Deploy: &composetypes.DeployConfig{Replicas: &three}},
		"web":  {Name: "web", Deploy: &composetypes.DeployConfig{Replicas: &one}},
		"db":   {Name: "db"},
		"cron": {Name: "cron", Deploy: &composetypes.DeployConfig{}},
	}}
	if got := ignoredReplicas(proj); !slices.Equal(got, []string{"api"}) {
		t.Fatalf("ignored = %v, want [api]", got)
	}
}

func TestDeployRefusesNameOfOtherStack(t *testing.T) {
	d := newFakeDaemon()
	d.add("demo-web-1", map[string]string{LabelProject: "demo-web", LabelService: "1"})
	cli := fakeClient(t, d)
	svc := composetypes.ServiceConfig{Name: "web", Image: "web:2"}
	proj := &composetypes.Project{Name: "demo", Services: composetypes.Services{"web": svc}}
	_, err := (&Service{}).deployService(context.Background(), cli, proj, svc, nil, 1)
	if err == nil || !strings.Contains(err.Error(), "taken by service 1 of stack demo-web") {
		t.Fatalf("err = %v, want a name conflict", err)
	}
	if len(d.removed) != 0 {
		t.Fatalf("removed %v", d.removed)
	}
}

// An old anonymous volume is kept only where the new config or the image
// still has an anonymous one.
func TestReplacedContainerKeepsAnonymousVolumes(t *testing.T) {
	id := func(c string) string { return strings.Repeat(c, 64) }
	old := []container.MountPoint{
		{Type: mount.TypeVolume, Name: id("a"), Destination: "/image", RW: true},
		{Type: mount.TypeVolume, Name: id("b"), Destination: "/compose", RW: true},
		{Type: mount.TypeVolume, Name: id("c"), Destination: "/gone", RW: true},
		{Type: mount.TypeVolume, Name: id("d"), Destination: "/now-named", RW: true},
		{Type: mount.TypeVolume, Name: "demo_removed", Destination: "/was-named", RW: true},
	}
	kept := []string{"/compose=" + id("b"), "/image=" + id("a"), "/now-named=demo_data"}
	fresh := []string{"/compose=", "/now-named=demo_data"}

	svc := composetypes.ServiceConfig{
		Name: "web", Image: "web:2",
		HealthCheck: &composetypes.HealthCheckConfig{Test: []string{"CMD", "true"}},
		Volumes: []composetypes.ServiceVolumeConfig{
			{Type: composetypes.VolumeTypeVolume, Target: "/compose"},
			{Type: composetypes.VolumeTypeVolume, Source: "data", Target: "/now-named"},
		},
	}
	named := svc
	named.ContainerName = "web"
	project := func(svc composetypes.ServiceConfig) *composetypes.Project {
		return &composetypes.Project{Name: "demo", Services: composetypes.Services{"web": svc},
			Volumes: composetypes.Volumes{"data": {Name: "demo_data"}}}
	}
	deploy := func(svc composetypes.ServiceConfig) func(*testing.T, *client.Client) {
		return func(t *testing.T, cli *client.Client) {
			if _, err := (&Service{}).deployService(t.Context(), cli, project(svc), svc, nil, 1); err != nil {
				t.Fatal(err)
			}
		}
	}
	summary := func(t *testing.T, cli *client.Client) container.Summary {
		cs, err := listServiceContainers(t.Context(), cli, "demo", "web")
		if err != nil || len(cs) != 1 {
			t.Fatalf("containers = %v, %v", cs, err)
		}
		return cs[0]
	}

	tests := []struct {
		name, container string
		replace         func(*testing.T, *client.Client)
		want            []string
	}{
		{"deploy", "demo-web-1", deploy(svc), kept},
		{"deploy with container_name", "web", deploy(named), kept},
		{"stop-first update", "demo-web-1", func(t *testing.T, cli *client.Client) {
			if _, err := stopFirstReplace(t.Context(), cli, summary(t, cli), "demo-web-1", project(svc), svc, nil); err != nil {
				t.Fatal(err)
			}
		}, kept},
		{"rollback", "demo-web-1", func(t *testing.T, cli *client.Client) {
			done := []replacedReplica{{replicaIndex: 1, newID: summary(t, cli).ID}}
			if n := doRollback(t.Context(), cli, project(svc), svc, nil, done, "web:1"); n != 1 {
				t.Fatalf("rolled back %d", n)
			}
		}, kept},
		// Both containers run at the same time and must not share data.
		{"start-first update", "demo-web-1", func(t *testing.T, cli *client.Client) {
			if _, err := startFirstReplace(t.Context(), cli, summary(t, cli), "demo-web-1", project(svc), svc, nil); err != nil {
				t.Fatal(err)
			}
		}, fresh},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := newFakeDaemon()
			d.imageVolumes = map[string]struct{}{"/image/": {}, "/now-named": {}}
			d.add(tt.container, map[string]string{LabelProject: "demo", LabelService: "web"})
			d.find(tt.container).mounts = old
			tt.replace(t, fakeClient(t, d))

			c := d.find(tt.container)
			if c == nil || c.mounts != nil {
				t.Fatalf("no new container %s", tt.container)
			}
			got := make([]string, 0, len(c.asked))
			for _, m := range c.asked {
				got = append(got, m.Target+"="+m.Source)
			}
			slices.Sort(got)
			if !slices.Equal(got, tt.want) {
				t.Errorf("volumes = %v\nwant %v", got, tt.want)
			}
		})
	}
}

// anonDemo is a service with an anonymous volume at /data, and the mounts
// of the container that has it now.
func anonDemo() (*composetypes.Project, composetypes.ServiceConfig, []container.MountPoint) {
	svc := composetypes.ServiceConfig{Name: "web", Image: "web:2",
		HealthCheck: &composetypes.HealthCheckConfig{Test: []string{"CMD", "true"}},
		Volumes:     []composetypes.ServiceVolumeConfig{{Type: composetypes.VolumeTypeVolume, Target: "/data"}}}
	proj := &composetypes.Project{Name: "demo", Services: composetypes.Services{"web": svc}}
	return proj, svc, []container.MountPoint{{Type: mount.TypeVolume, Name: strings.Repeat("a", 64), Destination: "/data", RW: true}}
}

var demoWeb = map[string]string{LabelProject: "demo", LabelService: "web"}

func TestParkedContainerIsNoReplica(t *testing.T) {
	proj, svc, mounts := anonDemo()
	parked := "demo-web-1" + parkedInfix + "1700000000"
	d := newFakeDaemon()
	for _, n := range []string{parked, "demo-web-1"} {
		d.add(n, demoWeb)
		d.find(n).mounts = mounts
	}
	cli := fakeClient(t, d)
	if _, err := (&Service{}).deployService(t.Context(), cli, proj, svc, nil, 1); err != nil {
		t.Fatal(err)
	}
	if len(d.byID) != 2 || d.find("demo-web-2") != nil {
		t.Errorf("containers = %v, want the parked one and demo-web-1", d.replicas())
	}
	if !slices.Equal(d.removed, []string{"demo-web-1"}) {
		t.Errorf("removed = %v", d.removed)
	}
}

// After an interrupted swap the parked container is the only one left.
func TestParkedContainerAloneIsReplaced(t *testing.T) {
	for _, name := range []string{"demo-web-1", "web"} {
		proj, svc, mounts := anonDemo()
		if name == "web" {
			svc.ContainerName = name
		}
		parked := name + parkedInfix + "1700000000"
		d := newFakeDaemon()
		d.add(parked, demoWeb)
		d.find(parked).mounts = mounts
		if _, err := (&Service{}).deployService(t.Context(), fakeClient(t, d), proj, svc, nil, 1); err != nil {
			t.Fatal(err)
		}
		c := d.find(name)
		if c == nil || len(d.byID) != 1 || len(c.asked) != 1 || c.asked[0].Source != mounts[0].Name {
			t.Errorf("%s: containers = %v, want one with the old volume", name, d.byID)
		}
	}
}

func TestRollingUpdateKeepsContainerName(t *testing.T) {
	proj, svc, mounts := anonDemo()
	svc.ContainerName = "web"
	proj.Services["web"] = svc
	d := newFakeDaemon()
	d.add("web", demoWeb)
	d.find("web").mounts = mounts
	old := d.find("web").id
	s := &Service{docker: docker.Wrap(fakeClient(t, d))}
	t.Cleanup(func() { _ = s.docker.Close() })
	if _, err := s.RollingReplace(t.Context(), proj, "web", RollingOptions{}); err != nil {
		t.Fatal(err)
	}
	if c := d.find("web"); c == nil || c.id == old || len(d.byID) != 1 {
		t.Errorf("containers = %v, want a new one called web", d.byID)
	}
}

// container_name was added to the file but not deployed yet.
func TestRollingUpdateRefusesTakenName(t *testing.T) {
	for name, other := range map[string]string{"other container": "web", "two replicas": "demo-web-2"} {
		t.Run(name, func(t *testing.T) {
			proj, svc, _ := anonDemo()
			svc.ContainerName = "web"
			proj.Services["web"] = svc
			d := newFakeDaemon()
			d.add("demo-web-1", demoWeb)
			labels := demoWeb
			if other == "web" {
				labels = nil
			}
			d.add(other, labels)
			s := &Service{docker: docker.Wrap(fakeClient(t, d))}
			t.Cleanup(func() { _ = s.docker.Close() })
			if _, err := s.RollingReplace(t.Context(), proj, "web", RollingOptions{}); err == nil {
				t.Error("no error")
			}
			if len(d.removed) != 0 || len(d.byID) != 2 {
				t.Errorf("removed %v, containers %v", d.removed, d.byID)
			}
		})
	}
}

// The client going away in the middle of a swap must not lose a container.
func TestSwapOutlivesRequest(t *testing.T) {
	proj, svc, mounts := anonDemo()
	d := newFakeDaemon()
	d.add("demo-web-1", demoWeb)
	d.find("demo-web-1").mounts = mounts
	old := d.find("demo-web-1").id
	ctx, cancel := context.WithCancel(t.Context())
	d.onStop = cancel
	_, err := (&Service{}).deployService(ctx, fakeClient(t, d), proj, svc, nil, 1)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
	if c := d.find("demo-web-1"); c == nil || c.id == old || c.asked[0].Source != mounts[0].Name || !c.started {
		t.Errorf("containers = %v, want the new one started", d.byID)
	}
}

func TestFailedRemoveKeepsOldContainer(t *testing.T) {
	proj, svc, mounts := anonDemo()
	d := newFakeDaemon()
	d.add("demo-web-1", demoWeb)
	d.find("demo-web-1").mounts = mounts
	old := d.find("demo-web-1").id
	d.keep = old
	if _, err := (&Service{}).deployService(t.Context(), fakeClient(t, d), proj, svc, nil, 1); err == nil {
		t.Fatal("no error")
	}
	if c := d.find("demo-web-1"); c == nil || c.id != old || !c.started || len(d.byID) != 1 {
		t.Errorf("containers = %v, want only the old one, started again", d.byID)
	}
}

func TestVolumesOfUnrelatedContainerAreNotTaken(t *testing.T) {
	proj, svc, mounts := anonDemo()
	svc.ContainerName = "vault"
	d := newFakeDaemon()
	d.add("vault", nil)
	d.find("vault").mounts = mounts
	if _, err := (&Service{}).deployService(t.Context(), fakeClient(t, d), proj, svc, nil, 1); err != nil {
		t.Fatal(err)
	}
	if got := d.find("vault").asked; len(got) != 1 || got[0].Source != "" {
		t.Errorf("mounts = %v, want a fresh volume", got)
	}
}

func TestRefusedCreateKeepsOldContainer(t *testing.T) {
	proj, svc, mounts := anonDemo()
	d := newFakeDaemon()
	d.refuse = true
	d.add("demo-web-1", demoWeb)
	d.find("demo-web-1").mounts = mounts
	_, err := (&Service{}).deployService(t.Context(), fakeClient(t, d), proj, svc, nil, 1)
	if err == nil || !strings.Contains(err.Error(), "invalid option") {
		t.Fatalf("err = %v", err)
	}
	if len(d.removed) != 0 {
		t.Errorf("removed %v", d.removed)
	}
}

func TestRollbackWithoutPreviousImageKeepsContainer(t *testing.T) {
	proj, svc, mounts := anonDemo()
	d := newFakeDaemon()
	d.noImage = true
	d.add("demo-web-1", demoWeb)
	d.find("demo-web-1").mounts = mounts
	done := []replacedReplica{{replicaIndex: 1, newID: d.find("demo-web-1").id}}
	if n := doRollback(t.Context(), fakeClient(t, d), proj, svc, nil, done, "web:1"); n != 0 || len(d.removed) != 0 {
		t.Fatalf("rolled back %d, removed %v", n, d.removed)
	}
}

func TestRollbackAfterContainerIsGone(t *testing.T) {
	d := newFakeDaemon()
	svc := composetypes.ServiceConfig{Name: "web", Image: "web:2",
		HealthCheck: &composetypes.HealthCheckConfig{Test: []string{"CMD", "true"}}}
	proj := &composetypes.Project{Name: "demo", Services: composetypes.Services{"web": svc}}
	done := []replacedReplica{{replicaIndex: 1, newID: strings.Repeat("f", 64)}}
	if n := doRollback(t.Context(), fakeClient(t, d), proj, svc, nil, done, "web:1"); n != 1 {
		t.Fatalf("rolled back %d, want 1", n)
	}
	if d.find("demo-web-1") == nil {
		t.Error("the replica was not created again")
	}
}
