package proxy

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/volume"
	"github.com/moby/moby/client"

	"github.com/dockmesh/dockmesh/internal/docker"
	"github.com/dockmesh/dockmesh/internal/notices"
)

// fakeDocker records calls in order and starts a fake admin API when the
// new container starts.
type fakeDocker struct {
	mu          sync.Mutex
	calls       []string
	exists      map[string]bool
	config      map[string]*container.Config
	autosave    []byte
	failCreate  bool
	failStartID string
	onStart     func(id string)
	created     []client.ContainerCreateOptions
}

func (f *fakeDocker) record(call string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call)
}

func (f *fakeDocker) ContainerInspect(_ context.Context, id string, _ client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.exists[id] {
		return client.ContainerInspectResult{}, cerrdefs.ErrNotFound
	}
	return client.ContainerInspectResult{Container: container.InspectResponse{ID: id, Config: f.config[id]}}, nil
}

func (f *fakeDocker) ContainerCreate(_ context.Context, o client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
	f.record("create " + o.Name)
	f.mu.Lock()
	f.created = append(f.created, o)
	f.mu.Unlock()
	if f.failCreate {
		return client.ContainerCreateResult{}, errors.New("create refused")
	}
	return client.ContainerCreateResult{ID: "new"}, nil
}

func (f *fakeDocker) ContainerStart(_ context.Context, id string, _ client.ContainerStartOptions) (client.ContainerStartResult, error) {
	f.record("start " + id)
	if id == f.failStartID {
		return client.ContainerStartResult{}, errors.New("start refused")
	}
	if f.onStart != nil {
		f.onStart(id)
	}
	return client.ContainerStartResult{}, nil
}

func (f *fakeDocker) ContainerStop(_ context.Context, id string, _ client.ContainerStopOptions) (client.ContainerStopResult, error) {
	f.record("stop " + id)
	return client.ContainerStopResult{}, nil
}

func (f *fakeDocker) ContainerRemove(_ context.Context, id string, _ client.ContainerRemoveOptions) (client.ContainerRemoveResult, error) {
	f.record("remove " + id)
	return client.ContainerRemoveResult{}, nil
}

func (f *fakeDocker) ContainerRename(_ context.Context, id string, o client.ContainerRenameOptions) (client.ContainerRenameResult, error) {
	f.record("rename " + id + " " + o.NewName)
	return client.ContainerRenameResult{}, nil
}

func (f *fakeDocker) CopyToContainer(_ context.Context, id string, o client.CopyToContainerOptions) (client.CopyToContainerResult, error) {
	b, err := io.ReadAll(o.Content)
	if err != nil {
		return client.CopyToContainerResult{}, err
	}
	if o.DestinationPath == "/config/caddy" && !bytes.Equal(b, f.autosave) {
		return client.CopyToContainerResult{}, errors.New("restored something other than the saved config")
	}
	f.record("copy " + id + " " + o.DestinationPath)
	return client.CopyToContainerResult{}, nil
}

func (f *fakeDocker) CopyFromContainer(_ context.Context, id string, o client.CopyFromContainerOptions) (client.CopyFromContainerResult, error) {
	f.record("read " + id + " " + o.SourcePath)
	return client.CopyFromContainerResult{Content: io.NopCloser(bytes.NewReader(f.autosave))}, nil
}

func (f *fakeDocker) VolumeCreate(_ context.Context, o client.VolumeCreateOptions) (client.VolumeCreateResult, error) {
	f.record("volume " + o.Name + " " + o.Labels[docker.LabelManaged])
	return client.VolumeCreateResult{Volume: volume.Volume{Name: o.Name}}, nil
}

type recordedNotice struct {
	active bool
	in     notices.RaiseInput
}

type noticeLog struct{ got []recordedNotice }

func (n *noticeLog) Set(_ context.Context, active bool, in notices.RaiseInput) error {
	n.got = append(n.got, recordedNotice{active, in})
	return nil
}

const (
	testAdminID  = "dockmesh-admin-0123456789abcdef0123456789abcdef"
	autosaveJSON = `{"admin":{"@id":"` + testAdminID + `","listen":"127.0.0.1:2019"}}`
)

func autosaveTar(t *testing.T) []byte {
	t.Helper()
	return tarOf(t, autosaveJSON)
}

func tarOf(t *testing.T, content string) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	body := []byte(content)
	if err := tw.WriteHeader(&tar.Header{Name: "autosave.json", Mode: 0o644, Size: int64(len(body))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// adminAPI answers to any admin ID and counts /load calls per server.
type adminAPI struct {
	mu    sync.Mutex
	loads int
	body  string
	// refuseLoad makes /load fail, as a config Caddy rejects would.
	refuseLoad bool
}

func (a *adminAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/load" {
		b, _ := io.ReadAll(r.Body)
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.refuseLoad {
			http.Error(w, "secret-from-caddy", http.StatusBadRequest)
			return
		}
		a.loads++
		a.body = string(b)
		return
	}
	_, _ = w.Write([]byte(`{}`))
}

func (a *adminAPI) loaded() (int, string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.loads, a.body
}

// serveSocket starts api on the service's admin socket.
func serveSocket(t *testing.T, s *Service, api http.Handler) {
	t.Helper()
	ln, err := net.Listen("unix", s.adminSocketPath())
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: api, ReadHeaderTimeout: time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
}

func legacyContainer(id string) *container.InspectResponse {
	return &container.InspectResponse{
		ID:         id,
		State:      &container.State{Running: true},
		Image:      "sha256:caddy",
		HostConfig: &container.HostConfig{NetworkMode: proxyNetworkMode, Binds: append([]string(nil), proxyVolumes...)},
		Config: &container.Config{
			Image: DefaultProxyImage,
			Cmd:   append([]string(nil), proxyCmd...),
			Labels: map[string]string{
				"dockmesh.component": "proxy",
				adminIDLabel:         testAdminID,
			},
		},
	}
}

func newSwitchService(t *testing.T) (*Service, *noticeLog) {
	t.Helper()
	s := newServiceDB(t)
	// Not t.TempDir: its long path doesn't fit a unix socket address.
	dir, err := os.MkdirTemp("", "dmsock")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	s.SetAdminSocketDir(dir)
	if err := s.ensureSocketDir(); err != nil {
		t.Fatal(err)
	}
	s.pullImage = func(context.Context, string) error { return nil }
	log := &noticeLog{}
	s.SetNotices(log)

	oldTimeout, oldLegacy := adminReadyTimeout, legacyEP
	adminReadyTimeout = 300 * time.Millisecond
	t.Cleanup(func() { adminReadyTimeout, legacyEP = oldTimeout, oldLegacy; adminEP.Store(nil) })
	return s, log
}

func useLegacyServer(t *testing.T, api http.Handler) {
	t.Helper()
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	legacyEP = &adminEndpoint{url: srv.URL}
}

func switchNotice(log *noticeLog) *recordedNotice {
	for i := len(log.got) - 1; i >= 0; i-- {
		if log.got[i].in.Key == noticeKeyAdminSwitch {
			return &log.got[i]
		}
	}
	return nil
}

func TestMoveAdminToSocket(t *testing.T) {
	s, log := newSwitchService(t)
	api := &adminAPI{}
	f := &fakeDocker{autosave: autosaveTar(t), onStart: func(string) { serveSocket(t, s, api) }}
	old := legacyContainer("old")

	if err := s.moveAdminToSocket(context.Background(), f, "caddy:test", old); err != nil {
		t.Fatal(err)
	}
	if s.legacyAdmin.Load() || !s.Enabled() {
		t.Fatalf("legacy=%v enabled=%v after a successful move", s.legacyAdmin.Load(), s.Enabled())
	}
	loads, body := api.loaded()
	if loads != 1 || !strings.Contains(body, "admin.sock") || strings.Contains(body, "2019") {
		t.Fatalf("loads=%d body=%s", loads, body)
	}
	for _, want := range []string{"volume dockmesh-caddy-data true", "volume dockmesh-caddy-config true", "create " + nextContainerName, "stop old", "start new", "remove old", "rename new " + ProxyContainerName} {
		if !slices.Contains(f.calls, want) {
			t.Errorf("missing %q in %v", want, f.calls)
		}
	}
	if n := switchNotice(log); n == nil || n.active {
		t.Fatalf("notice = %+v, want resolved", n)
	}
}

// A failure before the old container is stopped must not touch it.
func TestMoveAdminPreflightFailureLeavesOldRunning(t *testing.T) {
	s, log := newSwitchService(t)
	legacy := &adminAPI{}
	useLegacyServer(t, legacy)
	f := &fakeDocker{autosave: autosaveTar(t), failCreate: true}

	err := s.moveAdminToSocket(context.Background(), f, "caddy:test", legacyContainer("old"))
	if !errors.Is(err, ErrAdminSwitchFailed) {
		t.Fatalf("err = %v", err)
	}
	for _, c := range f.calls {
		if strings.HasPrefix(c, "stop") || strings.HasPrefix(c, "remove") {
			t.Fatalf("old container touched: %v", f.calls)
		}
	}
	assertKeptOld(t, s, log, legacy)
}

func assertKeptOld(t *testing.T, s *Service, log *noticeLog, legacy *adminAPI) {
	t.Helper()
	if !s.legacyAdmin.Load() || !s.Enabled() {
		t.Fatalf("legacy=%v enabled=%v, want the old container managed", s.legacyAdmin.Load(), s.Enabled())
	}
	// Pushing the socket listen address to the old container would lock
	// Dockmesh out of it.
	if loads, body := legacy.loaded(); loads == 0 || !strings.Contains(body, legacyAdminAddr) || strings.Contains(body, "admin.sock") {
		t.Fatalf("legacy loads=%d body=%s", loads, body)
	}
	n := switchNotice(log)
	if n == nil || !n.active || !strings.Contains(n.in.Body.In("en"), "restart the Dockmesh service") {
		t.Fatalf("notice = %+v", n)
	}
}

func TestMoveAdminRollsBackWhenNewContainerFails(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, s *Service, f *fakeDocker)
	}{
		{"does not start", func(_ *testing.T, _ *Service, f *fakeDocker) { f.failStartID = "new" }},
		{"admin never answers", func(*testing.T, *Service, *fakeDocker) {}},
		{"config rejected", func(t *testing.T, s *Service, f *fakeDocker) {
			f.onStart = func(id string) {
				if id == "new" {
					serveSocket(t, s, &adminAPI{refuseLoad: true})
				}
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, log := newSwitchService(t)
			legacy := &adminAPI{}
			useLegacyServer(t, legacy)
			f := &fakeDocker{autosave: autosaveTar(t)}
			tc.setup(t, s, f)

			err := s.moveAdminToSocket(context.Background(), f, "caddy:test", legacyContainer("old"))
			if !errors.Is(err, ErrAdminSwitchFailed) {
				t.Fatalf("err = %v", err)
			}
			for _, want := range []string{"stop old", "remove new", "copy old /config/caddy", "start old"} {
				if !slices.Contains(f.calls, want) {
					t.Errorf("missing %q in %v", want, f.calls)
				}
			}
			if slices.Contains(f.calls, "remove old") {
				t.Fatalf("old container removed: %v", f.calls)
			}
			assertKeptOld(t, s, log, legacy)
			if n := switchNotice(log); strings.Contains(n.in.Body.In("en"), "secret-from-caddy") {
				t.Fatalf("notice quotes Caddy's error: %s", n.in.Body.In("en"))
			}
		})
	}
}

// The config volume is shared, so after an interrupted move the autosave
// can be the new container's; the old one could not start from it.
func TestMoveAdminRefusesForeignAutosaveWhileOldRuns(t *testing.T) {
	cases := map[string]string{
		"socket listen": `{"admin":{"@id":"` + testAdminID + `","listen":"` + adminListen + `"}}`,
		"other id":      `{"admin":{"@id":"dockmesh-admin-ffffffffffffffffffffffffffffffff","listen":"127.0.0.1:2019"}}`,
		"garbage":       `not json`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			s, _ := newSwitchService(t)
			useLegacyServer(t, &adminAPI{})
			f := &fakeDocker{autosave: tarOf(t, body)}
			if err := s.moveAdminToSocket(context.Background(), f, "caddy:test", legacyContainer("old")); !errors.Is(err, ErrAdminSwitchFailed) {
				t.Fatalf("err = %v", err)
			}
			if slices.Contains(f.calls, "stop old") || slices.Contains(f.calls, "create "+nextContainerName) {
				t.Fatalf("old container touched: %v", f.calls)
			}
		})
	}
}

// An interrupted move left the old container stopped and the volume
// holding the new config: the move goes on, without a way back.
func TestMoveAdminContinuesAfterInterruptedMove(t *testing.T) {
	s, _ := newSwitchService(t)
	api := &adminAPI{}
	f := &fakeDocker{
		autosave: tarOf(t, `{"admin":{"listen":"`+adminListen+`"}}`),
		onStart:  func(string) { serveSocket(t, s, api) },
	}
	old := legacyContainer("old")
	old.State.Running = false
	if err := s.moveAdminToSocket(context.Background(), f, "caddy:test", old); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(f.calls, "start new") || slices.Contains(f.calls, "start old") {
		t.Fatalf("calls = %v", f.calls)
	}
}

func TestInContainerRefusesSocketDir(t *testing.T) {
	s := NewService(nil, nil, false)
	s.SetAdminSocketDir(t.TempDir())
	s.SetInContainer(func() bool { return true })
	if err := s.ensureSocketDir(); err == nil || !strings.Contains(err.Error(), "directly on the host") {
		t.Fatalf("err = %v", err)
	}
}

func TestDetectContainer(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "marker")
	old := containerMarkers
	containerMarkers = []string{marker}
	t.Cleanup(func() { containerMarkers = old })

	self := ""
	check := DetectContainer(func() string { return self })
	if check() {
		t.Fatal("detected a container with no marker and no ID")
	}
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if !check() {
		t.Fatal("marker file ignored while the daemon gives no answer")
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	self = "abc"
	if !check() {
		t.Fatal("an ID that arrives after startup is ignored")
	}
}

func TestIsOldManagedContainer(t *testing.T) {
	s := NewService(nil, nil, false)
	s.imageID = func(context.Context, string) string { return "sha256:caddy" }
	ctx := context.Background()
	if !s.isOldManagedContainer(ctx, legacyContainer("x")) {
		t.Fatal("old managed container not recognised")
	}
	tamper := []struct {
		name string
		mod  func(*container.InspectResponse)
	}{
		{"unknown image", func(c *container.InspectResponse) { c.Config.Image = "evil:latest" }},
		{"other image id", func(c *container.InspectResponse) { c.Image = "sha256:evil" }},
		{"other command", func(c *container.InspectResponse) { c.Config.Cmd = []string{"/evil"} }},
		{"entrypoint", func(c *container.InspectResponse) { c.Config.Entrypoint = []string{"/evil"} }},
		{"privileged", func(c *container.InspectResponse) { c.HostConfig.Privileged = true }},
		{"extra bind", func(c *container.InspectResponse) { c.HostConfig.Binds = append(c.HostConfig.Binds, "/:/host") }},
		{"no label", func(c *container.InspectResponse) { delete(c.Config.Labels, "dockmesh.component") }},
	}
	for _, tt := range tamper {
		c := legacyContainer("x")
		tt.mod(c)
		if s.isOldManagedContainer(ctx, c) {
			t.Errorf("%s: treated as an old managed container", tt.name)
		}
	}
}

// A version switch would restart the old container through the move.
func TestSwitchVersionWaitsForAdminMove(t *testing.T) {
	s, _ := newSwitchService(t)
	s.settings = &memSettings{}
	s.useLegacyAdmin()
	_, err := s.SwitchVersion(context.Background(), TestedVersions[0].Version)
	if !errors.Is(err, ErrAdminSwitchPending) {
		t.Fatalf("err = %v", err)
	}
}

func TestAdoptNextContainer(t *testing.T) {
	s := NewService(nil, nil, false)
	s.SetAdminSocketDir(t.TempDir())
	ours := &container.Config{Image: "caddy:test", Labels: map[string]string{"dockmesh.component": "proxy", specLabel: s.specHashFor("caddy:test")}}
	foreign := &container.Config{Image: "app:1", Labels: map[string]string{}}
	cases := []struct {
		name   string
		exists map[string]bool
		next   *container.Config
		want   string
	}{
		{"nothing pending", map[string]bool{ProxyContainerName: true}, nil, ""},
		{"old removed before the rename", map[string]bool{nextContainerName: true}, ours, "rename " + nextContainerName + " " + ProxyContainerName},
		{"old still there", map[string]bool{nextContainerName: true, ProxyContainerName: true}, ours, "remove " + nextContainerName},
		{"someone else's container", map[string]bool{nextContainerName: true, ProxyContainerName: true}, foreign, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeDocker{exists: tc.exists, config: map[string]*container.Config{nextContainerName: tc.next}}
			if err := s.adoptNextContainer(context.Background(), f); err != nil {
				t.Fatal(err)
			}
			if tc.want == "" && len(f.calls) != 0 || tc.want != "" && !slices.Contains(f.calls, tc.want) {
				t.Fatalf("calls = %v, want %q", f.calls, tc.want)
			}
		})
	}
}

func TestUsesTCPAdmin(t *testing.T) {
	s := NewService(nil, nil, false)
	s.SetAdminSocketDir(t.TempDir())
	if !usesTCPAdmin(legacyContainer("x")) {
		t.Error("container without the socket bind not recognised")
	}
	current := legacyContainer("x")
	current.HostConfig.Binds = s.proxyBinds()
	if usesTCPAdmin(current) {
		t.Error("container with the socket bind treated as legacy")
	}
	foreign := legacyContainer("x")
	foreign.Config.Labels = map[string]string{}
	if usesTCPAdmin(foreign) {
		t.Error("foreign container treated as legacy")
	}
}

func TestEnsureSocketDir(t *testing.T) {
	short := func(t *testing.T) string {
		t.Helper()
		d, err := os.MkdirTemp("", "dm")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(d) })
		return d
	}
	t.Run("created private", func(t *testing.T) {
		s := NewService(nil, nil, false)
		s.SetAdminSocketDir(short(t))
		if err := s.ensureSocketDir(); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(s.adminSocketDir)
		if err != nil || info.Mode().Perm() != 0o700 {
			t.Fatalf("mode = %v, err = %v", info.Mode(), err)
		}
	})
	t.Run("tightens an open one", func(t *testing.T) {
		s := NewService(nil, nil, false)
		s.SetAdminSocketDir(short(t))
		if err := os.Mkdir(s.adminSocketDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := s.ensureSocketDir(); err != nil {
			t.Fatal(err)
		}
		if info, _ := os.Stat(s.adminSocketDir); info.Mode().Perm() != 0o700 {
			t.Fatalf("mode = %v", info.Mode())
		}
	})
	t.Run("refuses a symlink", func(t *testing.T) {
		s := NewService(nil, nil, false)
		base := short(t)
		s.SetAdminSocketDir(base)
		if err := os.Symlink(short(t), s.adminSocketDir); err != nil {
			t.Fatal(err)
		}
		if err := s.ensureSocketDir(); err == nil {
			t.Fatal("symlink accepted")
		}
	})
	t.Run("refuses a path too long for a socket", func(t *testing.T) {
		s := NewService(nil, nil, false)
		s.SetAdminSocketDir("/" + strings.Repeat("a", maxSocketPath))
		if err := s.ensureSocketDir(); err == nil || !strings.Contains(err.Error(), "too long") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("refuses a colon", func(t *testing.T) {
		s := NewService(nil, nil, false)
		s.SetAdminSocketDir("/data:x")
		if err := s.ensureSocketDir(); err == nil || !strings.Contains(err.Error(), "colon") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestDialSocketRefusesNonSocket(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "plain")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(file, link); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{file, link, filepath.Join(dir, "missing")} {
		if c, err := dialSocket(context.Background(), p); err == nil {
			_ = c.Close()
			t.Errorf("%s: dial succeeded", p)
		}
	}
}

// The admin requests go through the socket, with the Host and Origin
// Caddy's enforce_origin accepts.
func TestAdminRequestsUseTheSocket(t *testing.T) {
	s, _ := newSwitchService(t)
	var host, origin string
	serveSocket(t, s, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		host, origin = r.Host, r.Header.Get("Origin")
	}))
	s.useSocketAdmin()
	if _, err := runningConfig(context.Background()); err != nil {
		t.Fatal(err)
	}
	if host != adminHost || origin != "http://"+adminHost {
		t.Fatalf("host=%q origin=%q", host, origin)
	}
}
