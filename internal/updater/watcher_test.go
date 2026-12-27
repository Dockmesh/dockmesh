package updater

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"
	"github.com/opencontainers/go-digest"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/db/dbtest"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/imagecheck"
	"github.com/dockmesh/dockmesh/internal/notifications"
)

// d is a well-formed digest named after s.
func d(s string) string {
	return digest.FromString(s).String()
}

// fakeHost runs containers of the given images, each image pulled with
// the given repo digest.
type fakeHost struct {
	host.Host
	id         string
	containers []container.Summary
	images     []image.Summary
	mu         sync.Mutex
	// listErr answers ListContainers when set; lists counts the calls and
	// onList runs during each.
	listErr error
	lists   int
	onList  func()
}

func (h *fakeHost) ID() string { return h.id }
func (h *fakeHost) ListContainers(context.Context, bool) ([]container.Summary, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.lists++
	if h.onList != nil {
		h.onList()
	}
	return h.containers, h.listErr
}
func (h *fakeHost) ListImages(context.Context, bool) ([]image.Summary, error) { return h.images, nil }

// run adds a container of ref whose image was pulled at digest.
func (h *fakeHost) run(ref, digest string, labels map[string]string) *fakeHost {
	id := fmt.Sprintf("sha256:img%d", len(h.images))
	repo := ref[:strings.LastIndex(ref, ":")]
	var repoDigests []string
	if digest != "" {
		repoDigests = []string{repo + "@" + digest}
	}
	h.images = append(h.images, image.Summary{ID: id, RepoDigests: repoDigests})
	h.containers = append(h.containers, container.Summary{ID: "c" + id, Image: ref, ImageID: id, Labels: labels})
	return h
}

type fakeHosts struct {
	mu       sync.Mutex
	hosts    map[string]*fakeHost
	offline  map[string]bool
	platform map[string]string
	// digests answer ImageDigests per host; nil host = too old an agent.
	digests  map[string]map[string]string
	asked    []string
	services map[string][]agents.SwarmService
	// servicesErr answers SwarmServices when set; serviceLists counts them.
	servicesErr  error
	serviceLists int
}

func newFakeHosts(hosts ...*fakeHost) *fakeHosts {
	f := &fakeHosts{hosts: map[string]*fakeHost{}, offline: map[string]bool{}, platform: map[string]string{},
		digests: map[string]map[string]string{}, services: map[string][]agents.SwarmService{}}
	for _, h := range hosts {
		f.hosts[h.id] = h
	}
	return f
}

func (f *fakeHosts) setOffline(id string, offline bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.offline[id] = offline
}

func (f *fakeHosts) List(context.Context) ([]host.Info, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []host.Info
	for id := range f.hosts {
		st := "online"
		if f.offline[id] {
			st = "offline"
		}
		out = append(out, host.Info{ID: id, Name: id, Status: st})
	}
	slices.SortFunc(out, func(a, b host.Info) int { return strings.Compare(a.ID, b.ID) })
	return out, nil
}

func (f *fakeHosts) Pick(id string) (host.Host, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.offline[id] {
		return nil, host.ErrAgentOffline
	}
	h, ok := f.hosts[id]
	if !ok {
		return nil, host.ErrUnknownHost
	}
	return h, nil
}

func (f *fakeHosts) DaemonInfo(_ context.Context, id string) (*agents.DaemonInfo, error) {
	p := f.platform[id]
	if p == "" {
		p = "linux/amd64"
	}
	os, arch, _ := strings.Cut(p, "/")
	return &agents.DaemonInfo{OS: os, Arch: arch}, nil
}

func (f *fakeHosts) ImageDigests(_ context.Context, id string, req agents.SwarmImageCheckReq) (agents.SwarmImageCheckResp, error) {
	f.mu.Lock()
	f.asked = append(f.asked, id)
	f.mu.Unlock()
	d, ok := f.digests[id]
	if !ok {
		return agents.SwarmImageCheckResp{}, host.ErrAgentNoImageDigests
	}
	var out agents.SwarmImageCheckResp
	for _, i := range req.Images {
		out.Results = append(out.Results, agents.SwarmImageDigest{Image: i.Image, Digest: d[i.Image]})
	}
	return out, nil
}

func (f *fakeHosts) SwarmServices(_ context.Context, id string) (agents.SwarmServicesResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.serviceLists++
	return agents.SwarmServicesResp{Services: f.services[id]}, f.servicesErr
}

type fakeClusters map[string]string // cluster id → read host

func (c fakeClusters) ClusterIDs(context.Context) ([]string, error) {
	var ids []string
	for id := range c {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids, nil
}

func (c fakeClusters) ReadHost(_ context.Context, id string) (string, error) { return c[id], nil }

func (c fakeClusters) ManagerOf(_ context.Context, hostID string) (string, error) {
	for id, h := range c {
		if h == hostID {
			return id, nil
		}
	}
	return "", nil
}

// fakeRegistry publishes a digest per image and, for multi-arch images,
// an index per digest.
type fakeRegistry struct {
	mu        sync.Mutex
	tags      map[string]imagecheck.Manifest
	indexes   map[string]map[string]string
	err       map[string]error
	heads     []string
	platforms int
	repoTags  map[string][]string
	tagLists  int
}

func newFakeRegistry() *fakeRegistry {
	return &fakeRegistry{tags: map[string]imagecheck.Manifest{}, indexes: map[string]map[string]string{}, err: map[string]error{},
		repoTags: map[string][]string{}}
}

func (r *fakeRegistry) Head(_ context.Context, ref, auth string) (imagecheck.Manifest, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.heads = append(r.heads, ref+" "+auth)
	if err := r.err[ref]; err != nil {
		return imagecheck.Manifest{}, err
	}
	m, ok := r.tags[ref]
	if !ok {
		return imagecheck.Manifest{}, imagecheck.ErrNotFound
	}
	return m, nil
}

func (r *fakeRegistry) Tags(_ context.Context, ref, _ string) ([]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	repo, _ := splitTag(ref)
	r.tagLists++
	if err := r.err[repo]; err != nil {
		return nil, err
	}
	return r.repoTags[repo], nil
}

func (r *fakeRegistry) Platforms(_ context.Context, _, digest, _ string) (map[string]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.platforms++
	idx, ok := r.indexes[digest]
	if !ok {
		return nil, imagecheck.ErrNotFound
	}
	return idx, nil
}

type fakeAuth map[string]string // host id → blob for every image

func (a fakeAuth) AuthForImages(_ context.Context, hostID string, images []string) (map[string]string, error) {
	out := map[string]string{}
	if b := a[hostID]; b != "" {
		for _, i := range images {
			out[i] = b
		}
	}
	return out, nil
}

type fakeNotifier struct {
	mu   sync.Mutex
	sent []notifications.EmitInput
}

func (n *fakeNotifier) Emit(_ context.Context, in notifications.EmitInput) (int64, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.sent = append(n.sent, in)
	return 1, nil
}

func (n *fakeNotifier) count() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.sent)
}

func newTestWatcher(t *testing.T, hosts *fakeHosts, reg *fakeRegistry) (*Watcher, *fakeNotifier) {
	t.Helper()
	database, err := dbtest.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	w := NewWatcher(database, 0)
	w.SetHosts(hosts)
	w.SetRegistry(reg)
	n := &fakeNotifier{}
	w.SetNotifier(n)
	return w, n
}

func mustGet(t *testing.T, w *Watcher, hostID, ref string) UpdateInfo {
	t.Helper()
	info, ok := w.Get(hostID, ref)
	if !ok {
		t.Fatalf("%s on %s not checked", ref, hostID)
	}
	return info
}

// The same tag can run different digests on two hosts: each host gets
// its own answer from one registry lookup.
func TestWatcherChecksEveryHost(t *testing.T) {
	hosts := newFakeHosts(
		(&fakeHost{id: "local"}).run("nginx:1.27", d("new"), nil),
		(&fakeHost{id: "a1"}).run("nginx:1.27", d("old"), nil).run("redis:7", d("r"), nil),
	)
	reg := newFakeRegistry()
	reg.tags["nginx:1.27"] = imagecheck.Manifest{Digest: d("new")}
	reg.tags["redis:7"] = imagecheck.Manifest{Digest: d("r")}
	w, n := newTestWatcher(t, hosts, reg)
	w.poll(context.Background(), nil)

	if mustGet(t, w, "local", "nginx:1.27").UpdateAvailable {
		t.Error("local runs the published digest but shows an update")
	}
	if !mustGet(t, w, "a1", "nginx:1.27").UpdateAvailable {
		t.Error("agent host runs an old digest but shows no update")
	}
	if mustGet(t, w, "a1", "redis:7").UpdateAvailable {
		t.Error("redis shows an update")
	}
	if len(reg.heads) != 2 {
		t.Errorf("registry asked %d times (%v), want once per image", len(reg.heads), reg.heads)
	}
	if n.count() != 1 {
		t.Fatalf("notifications = %d, want 1", n.count())
	}
	if got := n.sent[0].AnyOf; len(got) != 1 || got[0].HostID != "a1" {
		t.Errorf("notification reaches %+v, want host a1", got)
	}

	w.poll(context.Background(), nil)
	if n.count() != 1 {
		t.Error("second check notified again")
	}

	hosts.hosts["a1"].containers = hosts.hosts["a1"].containers[:1]
	w.poll(context.Background(), nil)
	checks, _ := w.Results(func(_, id string) bool { return id == "a1" })
	if len(checks) != 1 || checks[0].Image != "nginx:1.27" {
		t.Errorf("results after redis stopped = %+v", checks)
	}
}

// Hosts with different credentials for the same image ask the registry
// once each; hosts that share them ask once.
func TestWatcherLooksUpOncePerCredential(t *testing.T) {
	hosts := newFakeHosts(
		(&fakeHost{id: "local"}).run("ghcr.io/o/app:1", d("a"), nil),
		(&fakeHost{id: "a1"}).run("ghcr.io/o/app:1", d("a"), nil),
		(&fakeHost{id: "a2"}).run("ghcr.io/o/app:1", d("a"), nil),
	)
	reg := newFakeRegistry()
	reg.tags["ghcr.io/o/app:1"] = imagecheck.Manifest{Digest: d("a")}
	w, _ := newTestWatcher(t, hosts, reg)
	w.SetAuth(fakeAuth{"a1": "team-a", "a2": "team-a"})
	w.poll(context.Background(), nil)
	slices.Sort(reg.heads)
	want := []string{"ghcr.io/o/app:1 ", "ghcr.io/o/app:1 team-a"}
	if !slices.Equal(reg.heads, want) {
		t.Errorf("lookups = %q, want %q", reg.heads, want)
	}
}

// A multi-arch image rebuilt for another architecture is no update; a
// new manifest for the host's own platform is.
func TestWatcherComparesHostPlatform(t *testing.T) {
	tests := []struct {
		name     string
		platform string
		want     bool
	}{
		{"amd64 unchanged", "linux/amd64", false},
		{"arm/v7 rebuilt", "linux/arm/v7", true},
		{"arm64 unchanged", "linux/arm64", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hosts := newFakeHosts((&fakeHost{id: "local"}).run("app:1", d("idx-old"), nil))
			hosts.platform["local"] = tt.platform
			reg := newFakeRegistry()
			reg.tags["app:1"] = imagecheck.Manifest{Digest: d("idx-new"), MediaType: "application/vnd.oci.image.index.v1+json"}
			reg.indexes[d("idx-old")] = map[string]string{"linux/amd64": d("amd"), "linux/arm/v7": d("arm-old"), "linux/arm64/v8": d("a64")}
			reg.indexes[d("idx-new")] = map[string]string{"linux/amd64": d("amd"), "linux/arm/v7": d("arm-new"), "linux/arm64/v8": d("a64")}
			w, n := newTestWatcher(t, hosts, reg)
			w.poll(context.Background(), nil)
			info := mustGet(t, w, "local", "app:1")
			if info.UpdateAvailable != tt.want {
				t.Errorf("update = %v, want %v (%+v)", info.UpdateAvailable, tt.want, info)
			}
			if info.Platform == "" {
				t.Error("platform not recorded")
			}
			if tt.want != (n.count() == 1) {
				t.Errorf("notifications = %d", n.count())
			}
		})
	}
}

// The containerd image store lists an image once per name with the same
// ID; each name's digest counts.
func TestWatcherMergesImageEntries(t *testing.T) {
	h := &fakeHost{id: "local"}
	h.images = []image.Summary{
		{ID: "sha256:same", RepoDigests: []string{"reg.example/a@" + d("a")}},
		{ID: "sha256:same", RepoDigests: []string{"reg.example/b@" + d("a")}},
	}
	h.containers = []container.Summary{
		{ID: "c1", Image: "reg.example/a:1", ImageID: "sha256:same"},
		{ID: "c2", Image: "reg.example/b:1", ImageID: "sha256:same"},
	}
	reg := newFakeRegistry()
	reg.tags["reg.example/a:1"] = imagecheck.Manifest{Digest: d("a")}
	reg.tags["reg.example/b:1"] = imagecheck.Manifest{Digest: d("a")}
	w, _ := newTestWatcher(t, newFakeHosts(h), reg)
	w.poll(context.Background(), nil)
	for _, ref := range []string{"reg.example/a:1", "reg.example/b:1"} {
		if info := mustGet(t, w, "local", ref); info.Error != "" || info.LocalDigest != d("a") {
			t.Errorf("%s = %+v", ref, info)
		}
	}
}

// A host that pulled a single platform's manifest runs that digest; it is
// current when the index lists it for the host's platform.
func TestWatcherPlatformManifestDigest(t *testing.T) {
	hosts := newFakeHosts((&fakeHost{id: "local"}).run("app:1", d("amd"), nil))
	reg := newFakeRegistry()
	reg.tags["app:1"] = imagecheck.Manifest{Digest: d("idx"), MediaType: "application/vnd.docker.distribution.manifest.list.v2+json"}
	reg.indexes[d("idx")] = map[string]string{"linux/amd64": d("amd")}
	w, _ := newTestWatcher(t, hosts, reg)
	w.poll(context.Background(), nil)
	if mustGet(t, w, "local", "app:1").UpdateAvailable {
		t.Error("platform digest listed in the index shows an update")
	}
}

// A rate-limited registry leaves the last answer in place and raises no
// notification; the error is shown on the result.
func TestWatcherKeepsResultWhenRateLimited(t *testing.T) {
	hosts := newFakeHosts((&fakeHost{id: "local"}).run("nginx:1", d("old"), nil))
	reg := newFakeRegistry()
	reg.tags["nginx:1"] = imagecheck.Manifest{Digest: d("new")}
	w, n := newTestWatcher(t, hosts, reg)
	w.poll(context.Background(), nil)
	reg.err["nginx:1"] = imagecheck.ErrRateLimited
	w.poll(context.Background(), nil)
	info := mustGet(t, w, "local", "nginx:1")
	if !info.UpdateAvailable || info.RemoteDigest != d("new") || info.Error != imagecheck.ErrRateLimited.Error() {
		t.Errorf("after 429: %+v", info)
	}
	if n.count() != 1 {
		t.Errorf("notifications = %d, want 1", n.count())
	}
}

// Only a registry the server can't reach is looked up by the host's
// daemon; an agent too old for that says so.
func TestWatcherFallsBackToHost(t *testing.T) {
	hosts := newFakeHosts(
		(&fakeHost{id: "a1"}).run("lan.example:5000/app:1", d("old"), nil),
		(&fakeHost{id: "a2"}).run("lan.example:5000/app:1", d("old"), nil),
		(&fakeHost{id: "a3"}).run("nginx:1", d("n"), nil),
	)
	hosts.digests["a1"] = map[string]string{"lan.example:5000/app:1": d("new")}
	reg := newFakeRegistry()
	reg.err["lan.example:5000/app:1"] = fmt.Errorf("%w: dial tcp: no route", imagecheck.ErrUnreachable)
	reg.tags["nginx:1"] = imagecheck.Manifest{Digest: d("n")}
	w, _ := newTestWatcher(t, hosts, reg)
	w.poll(context.Background(), nil)

	a1 := mustGet(t, w, "a1", "lan.example:5000/app:1")
	if !a1.UpdateAvailable || !a1.ViaHost || a1.RemoteDigest != d("new") {
		t.Errorf("a1 = %+v", a1)
	}
	a2 := mustGet(t, w, "a2", "lan.example:5000/app:1")
	if a2.UpdateAvailable || !strings.Contains(a2.Error, "too old") {
		t.Errorf("a2 = %+v", a2)
	}
	slices.Sort(hosts.asked)
	if !slices.Equal(hosts.asked, []string{"a1", "a2"}) {
		t.Errorf("hosts asked = %v, want a1 and a2 only", hosts.asked)
	}
}

// An offline host keeps its last result, marked stale.
func TestWatcherOfflineHostIsStale(t *testing.T) {
	hosts := newFakeHosts((&fakeHost{id: "a1"}).run("nginx:1", d("old"), nil))
	reg := newFakeRegistry()
	reg.tags["nginx:1"] = imagecheck.Manifest{Digest: d("new")}
	w, _ := newTestWatcher(t, hosts, reg)
	w.poll(context.Background(), nil)
	hosts.offline["a1"] = true
	w.poll(context.Background(), nil)
	info := mustGet(t, w, "a1", "nginx:1")
	if !info.UpdateAvailable || !info.Stale {
		t.Errorf("offline host result = %+v", info)
	}
	_, targets := w.Results(func(string, string) bool { return true })
	if len(targets) != 1 || !targets[0].Offline {
		t.Errorf("targets = %+v", targets)
	}
}

// Swarm tasks are checked through their cluster's services, which are
// pinned to the digest of the whole image index.
func TestWatcherChecksClusterServices(t *testing.T) {
	hosts := newFakeHosts((&fakeHost{id: "m1"}).run("app:1", d("idx-old"), swarmLabels))
	hosts.services["m1"] = []agents.SwarmService{
		{Name: "web_app", Image: "app:1@" + d("idx-old")},
		{Name: "web_cache", Image: "redis:7@" + d("r")},
	}
	reg := newFakeRegistry()
	reg.tags["app:1"] = imagecheck.Manifest{Digest: d("idx-new"), MediaType: "application/vnd.oci.image.index.v1+json"}
	reg.tags["redis:7"] = imagecheck.Manifest{Digest: d("r")}
	w, n := newTestWatcher(t, hosts, reg)
	w.SetClusters(fakeClusters{"swarm1": "m1"})
	w.poll(context.Background(), nil)

	if _, ok := w.Get("m1", "app:1"); ok {
		t.Error("swarm task checked as a host container")
	}
	checks, _ := w.Results(func(kind, _ string) bool { return kind == KindCluster })
	if len(checks) != 2 {
		t.Fatalf("cluster checks = %+v", checks)
	}
	app := checks[0]
	if app.Image != "app:1" || !app.UpdateAvailable || app.ClusterID != "swarm1" || !slices.Equal(app.Services, []string{"web_app"}) {
		t.Errorf("app = %+v", app)
	}
	if reg.platforms != 0 {
		t.Error("cluster check compared a platform")
	}
	if n.count() != 1 || n.sent[0].AnyOf[0].ClusterID != "swarm1" {
		t.Errorf("notifications = %+v", n.sent)
	}
}

// One notification per image however many hosts got the update.
func TestWatcherGroupsNotifications(t *testing.T) {
	hosts := newFakeHosts(
		(&fakeHost{id: "local"}).run("nginx:1", d("old"), nil),
		(&fakeHost{id: "a1"}).run("nginx:1", d("old"), nil),
		(&fakeHost{id: "a2"}).run("nginx:1", d("old"), nil).run("redis:7", d("old"), nil),
	)
	reg := newFakeRegistry()
	reg.tags["nginx:1"] = imagecheck.Manifest{Digest: d("new")}
	reg.tags["redis:7"] = imagecheck.Manifest{Digest: d("new")}
	w, n := newTestWatcher(t, hosts, reg)
	w.poll(context.Background(), nil)
	if n.count() != 2 {
		t.Fatalf("notifications = %d, want one per image", n.count())
	}
	for _, in := range n.sent {
		if strings.HasPrefix(in.Title, "Image update available: nginx:1") && len(in.AnyOf) != 3 {
			t.Errorf("nginx notification reaches %+v", in.AnyOf)
		}
		if in.HostID != "" {
			t.Errorf("grouped notification names host %s", in.HostID)
		}
	}
	reg.tags["nginx:1"] = imagecheck.Manifest{Digest: d("newer")}
	w.poll(context.Background(), nil)
	if n.count() != 3 {
		t.Errorf("a newer release raised %d notifications in total, want 3", n.count())
	}
}

// Check now runs at most once a minute per key.
func TestWatcherCheckNowRateLimited(t *testing.T) {
	hosts := newFakeHosts((&fakeHost{id: "local"}).run("nginx:1", d("a"), nil))
	reg := newFakeRegistry()
	reg.tags["nginx:1"] = imagecheck.Manifest{Digest: d("a")}
	w, _ := newTestWatcher(t, hosts, reg)
	defer w.Stop()
	if _, started := w.CheckNow("", nil); !started {
		t.Fatal("first check did not start")
	}
	wait, started := w.CheckNow("", nil)
	if started || wait <= 0 || wait > ManualCheckEvery {
		t.Errorf("second check: started %v, wait %v", started, wait)
	}
	if _, started := w.CheckNow("host:local", &Targets{Hosts: []string{"local"}}); !started {
		t.Error("check of one host blocked by the global one")
	}
	w.Stop()
	if _, ok := w.Get("local", "nginx:1"); !ok {
		t.Error("manual check stored nothing")
	}
	if _, started := w.CheckNow("host:other", &Targets{Hosts: []string{"other"}}); started {
		t.Error("check started after Stop")
	}
}

// Results and notified state survive a restart; an upgrade from the
// single-host table does not notify again.
func TestWatcherRestartDoesNotNotifyAgain(t *testing.T) {
	database, err := dbtest.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	hosts := newFakeHosts((&fakeHost{id: "local"}).run("nginx:1", d("old"), nil))
	reg := newFakeRegistry()
	reg.tags["nginx:1"] = imagecheck.Manifest{Digest: d("new")}
	if _, err := database.Exec(`INSERT INTO image_update_results
		(target_kind, target_id, image, update_available, local_digest, remote_digest, notified_digest, checked_at)
		VALUES ('host', 'local', 'nginx:1', 1, ?, ?, ?, ?)`, d("old"), d("new"), d("new"), time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		w := NewWatcher(database, 0)
		w.SetHosts(hosts)
		w.SetRegistry(reg)
		n := &fakeNotifier{}
		w.SetNotifier(n)
		w.load(context.Background())
		w.poll(context.Background(), nil)
		if n.count() != 0 {
			t.Fatalf("restart notified again: %+v", n.sent)
		}
		if !mustGet(t, w, "local", "nginx:1").UpdateAvailable {
			t.Fatal("update lost")
		}
	}
}

func TestWatcherHostListError(t *testing.T) {
	hosts := newFakeHosts(&fakeHost{id: "local"})
	reg := newFakeRegistry()
	w, _ := newTestWatcher(t, hosts, reg)
	w.SetHosts(errHosts{hosts})
	w.poll(context.Background(), nil)
	_, targets := w.Results(func(string, string) bool { return true })
	if len(targets) != 1 || targets[0].Error == "" {
		t.Errorf("targets = %+v", targets)
	}
}

type errHosts struct{ *fakeHosts }

func (e errHosts) Pick(string) (host.Host, error) { return nil, errors.New("docker unavailable") }

// What a host sends back is checked: a digest must be a digest and an
// error one of the short reasons; a Swarm service's pin must be a digest.
func TestWatcherValidatesHostAnswers(t *testing.T) {
	hosts := newFakeHosts(
		(&fakeHost{id: "a1"}).run("lan.example:5000/app:1", d("old"), nil).run("lan.example:5000/db:1", d("old"), nil),
		(&fakeHost{id: "m1"}),
	)
	hosts.digests["a1"] = map[string]string{"lan.example:5000/app:1": "sha256:x/../../_catalog"}
	hosts.services["m1"] = []agents.SwarmService{{Name: "web_app", Image: "nginx:1@sha256:x/../../_catalog?n=1"}}
	reg := newFakeRegistry()
	reg.err["lan.example:5000/app:1"] = imagecheck.ErrUnreachable
	reg.err["lan.example:5000/db:1"] = imagecheck.ErrUnreachable
	w, n := newTestWatcher(t, hosts, reg)
	w.SetClusters(fakeClusters{"swarm1": "m1"})
	w.poll(context.Background(), nil)
	app := mustGet(t, w, "a1", "lan.example:5000/app:1")
	if app.UpdateAvailable || app.RemoteDigest != "" || app.Error == "" {
		t.Errorf("invalid digest from the host = %+v", app)
	}
	if db := mustGet(t, w, "a1", "lan.example:5000/db:1"); db.UpdateAvailable {
		t.Errorf("missing digest = %+v", db)
	}
	checks, _ := w.Results(func(kind, _ string) bool { return kind == KindCluster })
	if len(checks) != 1 || checks[0].LocalDigest != "" || checks[0].Error == "" {
		t.Errorf("cluster with an invalid pin = %+v", checks)
	}
	if n.count() != 0 {
		t.Errorf("notifications = %d", n.count())
	}
	if got := knownReason("visit http://evil to fix"); got != "the registry lookup failed" {
		t.Errorf("free text from a host passed on: %q", got)
	}
}

// After a server restart the first check runs before the agents are back:
// each is checked again once it connects, not at the next scheduled check.
func TestWatcherRechecksHostsWhenAgentsConnect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hosts := newFakeHosts(
			(&fakeHost{id: "local"}).run("nginx:1.27", d("n"), nil),
			(&fakeHost{id: "a1"}).run("nginx:1.27", d("n"), nil),
			(&fakeHost{id: "a2"}).run("nginx:1.27", d("n"), nil),
			(&fakeHost{id: "a3"}).run("nginx:1.27", d("n"), nil),
		)
		for _, id := range []string{"a1", "a2", "a3"} {
			hosts.setOffline(id, true)
		}
		hosts.services["a1"] = []agents.SwarmService{{Name: "web", Image: "nginx:1.27@" + d("n")}}
		reg := newFakeRegistry()
		reg.tags["nginx:1.27"] = imagecheck.Manifest{Digest: d("n")}
		clusters := &lateCluster{hosts: hosts, id: "c1", manager: "a1"}
		w := NewWatcher(nil, 0)
		w.SetHosts(hosts)
		w.SetClusters(clusters)
		w.SetRegistry(reg)
		w.Start(context.Background())
		defer w.Stop()
		synctest.Wait()

		stale := func() []string {
			var ids []string
			_, targets := w.Results(func(_, _ string) bool { return true })
			for _, s := range targets {
				if s.stale() {
					ids = append(ids, s.ID)
				}
			}
			slices.Sort(ids)
			return ids
		}
		if got := stale(); !slices.Equal(got, []string{"a1", "a2", "a3", "c1"}) {
			t.Fatalf("stale before the agents connect = %v", got)
		}

		for _, id := range []string{"a1", "a2"} {
			hosts.setOffline(id, false)
			w.HostConnected(id)
			time.Sleep(time.Second)
		}
		time.Sleep(connectDelay)
		synctest.Wait()
		if got := stale(); !slices.Equal(got, []string{"a3"}) {
			t.Errorf("stale after a1 and a2 connected = %v, want only a3", got)
		}
		if mustGet(t, w, "a1", "nginx:1.27").Stale {
			t.Error("the result of a1 is still stale")
		}
		if len(reg.heads) != 2 {
			t.Errorf("registry asked %d times, want once at start and once for both hosts", len(reg.heads))
		}

		// A reconnect of a host the last check could read costs no lookup.
		w.HostConnected("a1")
		time.Sleep(2 * connectDelay)
		synctest.Wait()
		if len(reg.heads) != 2 {
			t.Error("a reconnect of an already checked host asked the registry again")
		}

		hosts.setOffline("a3", false)
		w.HostConnected("a3")
		time.Sleep(2 * connectDelay)
		synctest.Wait()
		if got := stale(); len(got) != 0 {
			t.Errorf("stale after every agent connected = %v", got)
		}
	})
}

// A connected agent whose host can't be read, or a cluster whose services
// can't, is checked once when it connects, not on every reconnect.
func TestWatcherDoesNotRecheckBrokenTargetsOnEveryReconnect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a1 := &fakeHost{id: "a1", listErr: errors.New("no answer")}
		hosts := newFakeHosts(a1, &fakeHost{id: "a2"})
		hosts.servicesErr = errors.New("no answer")
		hosts.setOffline("a1", true)
		hosts.setOffline("a2", true)
		clusters := &lateCluster{hosts: hosts, id: "c1", manager: "a2"}
		w := NewWatcher(nil, 0)
		w.SetHosts(hosts)
		w.SetClusters(clusters)
		w.SetRegistry(newFakeRegistry())
		w.Start(context.Background())
		defer w.Stop()
		synctest.Wait()

		hosts.setOffline("a1", false)
		hosts.setOffline("a2", false)
		for range 600 {
			w.HostConnected("a1")
			w.HostConnected("a2")
			time.Sleep(time.Second)
		}
		synctest.Wait()
		a1.mu.Lock()
		defer a1.mu.Unlock()
		hosts.mu.Lock()
		defer hosts.mu.Unlock()
		if a1.lists != 1 || hosts.serviceLists != 1 {
			t.Errorf("host read %d times and cluster %d times in 10 minutes of reconnects, want once each", a1.lists, hosts.serviceLists)
		}
	})
}

// Agents that connect and drop while a slow cluster is probed leave the
// watcher idle at least half of the time.
func TestWatcherPausesAfterASlowRecheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hosts := newFakeHosts(&fakeHost{id: "a1"})
		clusters := &lateCluster{hosts: hosts, id: "c1", manager: "a1", hang: 20 * time.Second}
		w := NewWatcher(nil, 0)
		w.SetHosts(hosts)
		w.SetClusters(clusters)
		w.SetRegistry(newFakeRegistry())
		w.Start(context.Background())
		defer w.Stop()
		const span = 20 * time.Minute
		for start := time.Now(); time.Since(start) < span; time.Sleep(time.Second) {
			w.HostConnected("a1")
		}
		if busy := time.Duration(clusters.probes.Load()) * clusters.hang; busy > span/2+2*clusters.hang {
			t.Errorf("busy for %s of %s", busy, span)
		}
	})
}

// A slow recheck delays only a reconnect right after it.
func TestWatcherRechecksSoonAfterALongPause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hosts := newFakeHosts(&fakeHost{id: "a1"}, &fakeHost{id: "a2"})
		hosts.setOffline("a2", true)
		clusters := &lateCluster{hosts: hosts, id: "c1", manager: "a1", hang: 5 * time.Minute}
		w := NewWatcher(nil, 0)
		w.SetHosts(hosts)
		w.SetClusters(clusters)
		w.SetRegistry(newFakeRegistry())
		w.Start(context.Background())
		defer w.Stop()
		w.HostConnected("a1")
		time.Sleep(20 * time.Minute)
		hosts.setOffline("a2", false)
		w.HostConnected("a2")
		time.Sleep(connectDelay + time.Second)
		synctest.Wait()
		_, targets := w.Results(func(_, id string) bool { return id == "a2" })
		if len(targets) != 1 || targets[0].Offline {
			t.Errorf("a2 after %s = %+v, want it checked", connectDelay, targets)
		}
	})
}

// An agent that drops while its host is read counts as offline, so its next
// connect causes a check. The stored status is not asked: it can lag behind.
func TestWatcherTreatsADropDuringTheReadAsOffline(t *testing.T) {
	a1 := &fakeHost{id: "a1", listErr: errors.New("connection closed")}
	hosts := newFakeHosts(a1)
	a1.onList = func() { hosts.setOffline("a1", true) }
	w, _ := newTestWatcher(t, hosts, newFakeRegistry())
	w.poll(context.Background(), nil)
	_, targets := w.Results(func(_, _ string) bool { return true })
	if len(targets) != 1 || !targets[0].Offline || targets[0].Error != "" {
		t.Errorf("target = %+v, want offline", targets)
	}
}

// lateCluster is readable only while its manager's agent is connected.
type lateCluster struct {
	hosts       *fakeHosts
	id, manager string
	// hang makes every read host lookup fail after that long.
	hang   time.Duration
	probes atomic.Int64
}

func (c *lateCluster) ClusterIDs(context.Context) ([]string, error) { return []string{c.id}, nil }
func (c *lateCluster) ManagerOf(_ context.Context, hostID string) (string, error) {
	if hostID != c.manager {
		return "", nil
	}
	return c.id, nil
}
func (c *lateCluster) ReadHost(context.Context, string) (string, error) {
	c.probes.Add(1)
	if c.hang > 0 {
		time.Sleep(c.hang)
		return "", errors.New("no manager answers")
	}
	if _, err := c.hosts.Pick(c.manager); err != nil {
		return "", err
	}
	return c.manager, nil
}

// An image the compose file pins by digest is listed as pinned: no error,
// no registry or daemon lookup. A service whose tag the deploy resolved to
// a digest is still checked.
func TestWatcherSkipsImagesPinnedByDigest(t *testing.T) {
	pinnedPG, untagged := "postgres:17-alpine@"+d("pg"), "ghcr.io/x/app@"+d("app")
	run := func(id string) *fakeHost {
		h := &fakeHost{id: id}
		for i, ref := range []string{pinnedPG, untagged} {
			img := fmt.Sprintf("sha256:pin%d", i)
			h.images = append(h.images, image.Summary{ID: img})
			h.containers = append(h.containers, container.Summary{ID: "p" + img, Image: ref, ImageID: img, Labels: map[string]string{LabelSemver: "minor"}})
		}
		return h.run("alpine:3.20", d("alpine"), nil)
	}
	hosts := newFakeHosts(run("local"), run("a1"))
	hosts.services["local"] = []agents.SwarmService{
		{ID: "1", Name: "shop_db", Image: pinnedPG, ImagePinned: true},
		{ID: "2", Name: "shop_db2", Image: "postgres:17-alpine@" + d("pg")},
	}
	reg := newFakeRegistry()
	reg.tags["alpine:3.20"] = imagecheck.Manifest{Digest: d("alpine")}
	reg.tags["postgres:17-alpine"] = imagecheck.Manifest{Digest: d("newer")}
	w, _ := newTestWatcher(t, hosts, reg)
	w.SetClusters(fakeClusters{"c1": "local"})
	w.poll(context.Background(), nil)

	checks, _ := w.Results(func(_, _ string) bool { return true })
	pinned := 0
	for _, c := range checks {
		want := strings.Contains(c.Image, "@")
		if c.Pinned != want || c.Error != "" || want && (c.UpdateAvailable || c.NewerTag != "") {
			t.Errorf("%s %s%s: %+v", c.Image, c.HostID, c.ClusterID, c)
		}
		if want {
			pinned++
		}
		if c.Image == "postgres:17-alpine" && (!c.UpdateAvailable || !slices.Equal(c.Services, []string{"shop_db2"})) {
			t.Errorf("service resolved from a tag: %+v", c)
		}
	}
	if pinned != 5 || len(checks) != 8 {
		t.Errorf("%d pinned of %d checks, want 5 of 8", pinned, len(checks))
	}
	slices.Sort(reg.heads)
	if !slices.Equal(reg.heads, []string{"alpine:3.20 ", "postgres:17-alpine "}) || reg.tagLists != 0 || len(hosts.asked) != 0 {
		t.Errorf("lookups %q, %d tag lists, daemons asked %v", reg.heads, reg.tagLists, hosts.asked)
	}
}

// brokenClusters can't list its clusters.
type brokenClusters struct{ fakeClusters }

func (brokenClusters) ClusterIDs(context.Context) ([]string, error) {
	return nil, errors.New("database is locked")
}

// shortHosts answers with an incomplete list and an error, as the host
// registry does when the agents can't be read.
type shortHosts struct{ *fakeHosts }

func (shortHosts) List(context.Context) ([]host.Info, error) {
	return []host.Info{{ID: "local"}}, errors.New("database is locked")
}

// checkedTargets returns "kind/id" of every target with a status, a
// result in memory or a stored result.
func checkedTargets(t *testing.T, w *Watcher) (status, results, stored []string) {
	t.Helper()
	w.mu.RLock()
	for k := range w.targets {
		status = append(status, k.kind+"/"+k.id)
	}
	for k := range w.cache {
		results = append(results, k.kind+"/"+k.id)
	}
	w.mu.RUnlock()
	for _, k := range w.storedTargets(context.Background()) {
		stored = append(stored, k.kind+"/"+k.id)
	}
	slices.Sort(status)
	slices.Sort(results)
	slices.Sort(stored)
	return status, results, stored
}

func TestWatcherForgetsDeletedTargets(t *testing.T) {
	all := []string{"cluster/c1", "cluster/c2", "host/a1", "host/a2", "host/local"}
	tests := []struct {
		name   string
		change func(w *Watcher, hosts *fakeHosts)
		want   []string
	}{
		{"nothing deleted", func(*Watcher, *fakeHosts) {}, all},
		{"host deleted", func(_ *Watcher, h *fakeHosts) { delete(h.hosts, "a1") },
			[]string{"cluster/c1", "cluster/c2", "host/a2", "host/local"}},
		{"cluster deleted", func(w *Watcher, _ *fakeHosts) { w.SetClusters(fakeClusters{"c2": "local"}) },
			[]string{"cluster/c2", "host/a1", "host/a2", "host/local"}},
		{"host offline", func(_ *Watcher, h *fakeHosts) { h.setOffline("a1", true) }, all},
		{"host list unreadable", func(w *Watcher, h *fakeHosts) { w.SetHosts(shortHosts{h}) }, all},
		{"cluster list unreadable", func(w *Watcher, _ *fakeHosts) { w.SetClusters(brokenClusters{}) }, all},
		{"cluster list unreadable, host deleted", func(w *Watcher, h *fakeHosts) {
			w.SetClusters(brokenClusters{})
			delete(h.hosts, "a1")
		}, []string{"cluster/c1", "cluster/c2", "host/a2", "host/local"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hosts := newFakeHosts()
			for _, id := range []string{"local", "a1", "a2"} {
				hosts.hosts[id] = (&fakeHost{id: id}).run("nginx:1", d("old"), nil)
			}
			hosts.services["local"] = []agents.SwarmService{{Name: "web", Image: "nginx:1@" + d("old")}}
			reg := newFakeRegistry()
			reg.tags["nginx:1"] = imagecheck.Manifest{Digest: d("new")}
			w, _ := newTestWatcher(t, hosts, reg)
			w.SetClusters(fakeClusters{"c1": "local", "c2": "local"})
			w.poll(context.Background(), nil)
			if status, results, stored := checkedTargets(t, w); !slices.Equal(status, all) || !slices.Equal(results, all) || !slices.Equal(stored, all) {
				t.Fatalf("before: status %v, results %v, stored %v", status, results, stored)
			}
			tt.change(w, hosts)
			w.poll(context.Background(), &Targets{Hosts: []string{"local"}})
			status, results, stored := checkedTargets(t, w)
			if !slices.Equal(status, tt.want) || !slices.Equal(results, tt.want) || !slices.Equal(stored, tt.want) {
				t.Errorf("status %v, results %v, stored %v; want %v", status, results, stored, tt.want)
			}
		})
	}
}

// The stored checks of a host that was deleted while the server was down
// go with the first check after the start.
func TestWatcherForgetsHostsDeletedWhileStopped(t *testing.T) {
	hosts := newFakeHosts((&fakeHost{id: "local"}).run("nginx:1", d("old"), nil), (&fakeHost{id: "a1"}).run("nginx:1", d("old"), nil))
	reg := newFakeRegistry()
	reg.tags["nginx:1"] = imagecheck.Manifest{Digest: d("new")}
	w, _ := newTestWatcher(t, hosts, reg)
	w.poll(context.Background(), nil)
	delete(hosts.hosts, "a1")
	for range 2 {
		next := NewWatcher(w.db, 0)
		next.SetHosts(hosts)
		next.SetRegistry(reg)
		next.load(context.Background())
		next.poll(context.Background(), nil)
		want := []string{"host/local"}
		if status, results, stored := checkedTargets(t, next); !slices.Equal(status, want) || !slices.Equal(results, want) || !slices.Equal(stored, want) {
			t.Fatalf("status %v, results %v, stored %v; want %v", status, results, stored, want)
		}
	}
}

// A check that read a host before it was deleted doesn't bring it back
// and announces nothing for it.
func TestWatcherForgetDuringACheck(t *testing.T) {
	a1 := (&fakeHost{id: "a1"}).run("nginx:1", d("old"), nil)
	hosts := newFakeHosts(a1)
	reg := newFakeRegistry()
	reg.tags["nginx:1"] = imagecheck.Manifest{Digest: d("new")}
	w, n := newTestWatcher(t, hosts, reg)
	a1.onList = func() { w.Forget(context.Background(), KindHost, "a1") }
	// The list can't be read after the check, so only Forget keeps a1 out.
	w.SetHosts(&failingLists{fakeHosts: hosts, good: 2})
	w.poll(context.Background(), nil)
	if status, results, stored := checkedTargets(t, w); len(status)+len(results)+len(stored) != 0 {
		t.Errorf("status %v, results %v, stored %v; want none", status, results, stored)
	}
	if n.count() != 0 {
		t.Errorf("notifications = %+v", n.sent)
	}
	a1.onList = nil
	w.SetHosts(hosts)
	w.poll(context.Background(), nil)
	mustGet(t, w, "a1", "nginx:1")
}

// failingLists lists its hosts good times and fails after that.
type failingLists struct {
	*fakeHosts
	good int
}

func (l *failingLists) List(ctx context.Context) ([]host.Info, error) {
	if l.good--; l.good < 0 {
		return nil, errors.New("database is locked")
	}
	return l.fakeHosts.List(ctx)
}

// A host deleted with the command line goes before the registries are
// asked, not after a check that may take minutes.
func TestWatcherForgetsDeletedTargetsBeforeTheLookups(t *testing.T) {
	hosts := newFakeHosts((&fakeHost{id: "a1"}).run("nginx:1", d("old"), nil), &fakeHost{id: "local"})
	reg := newFakeRegistry()
	reg.tags["nginx:1"] = imagecheck.Manifest{Digest: d("new")}
	w, _ := newTestWatcher(t, hosts, reg)
	w.poll(context.Background(), nil)
	delete(hosts.hosts, "a1")
	var during []string
	hosts.hosts["local"].onList = func() { _, during, _ = checkedTargets(t, w) }
	w.poll(context.Background(), nil)
	if len(during) != 0 {
		t.Errorf("results during the check = %v, want none", during)
	}
}

// An image that no container uses any more stays out of the results while
// its host is offline and after a restart, and is not announced again when
// it comes back.
func TestWatcherHidesRemovedImages(t *testing.T) {
	ctx := context.Background()
	running := func() *fakeHost { return (&fakeHost{id: "a1"}).run("nginx:1", d("old"), nil) }
	hosts := newFakeHosts(running())
	reg := newFakeRegistry()
	reg.tags["nginx:1"] = imagecheck.Manifest{Digest: d("new")}
	w, n := newTestWatcher(t, hosts, reg)
	w.poll(ctx, nil)
	shown := func(w *Watcher) int {
		t.Helper()
		list, _ := w.Results(func(string, string) bool { return true })
		return len(list)
	}
	if shown(w) != 1 || n.count() != 1 {
		t.Fatalf("before: %d results, %d notifications", shown(w), n.count())
	}

	hosts.hosts["a1"] = &fakeHost{id: "a1"}
	w.poll(ctx, nil)
	hosts.setOffline("a1", true)
	w.poll(ctx, nil)
	if got := shown(w); got != 0 {
		t.Errorf("host offline: %d results", got)
	}
	next := NewWatcher(w.db, 0)
	next.SetHosts(hosts)
	next.SetRegistry(reg)
	next.SetNotifier(n)
	next.load(ctx)
	if got := shown(next); got != 0 {
		t.Errorf("after a restart: %d results", got)
	}

	hosts.setOffline("a1", false)
	hosts.hosts["a1"] = running()
	next.poll(ctx, nil)
	if shown(next) != 1 || n.count() != 1 {
		t.Errorf("image back: %d results, %d notifications", shown(next), n.count())
	}
}
