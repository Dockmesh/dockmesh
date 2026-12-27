package compose

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	composetypes "github.com/compose-spec/compose-go/v2/types"
	"github.com/dockmesh/dockmesh/internal/docker"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
)

func TestMain(m *testing.M) {
	fallbackWait, pollInterval = 20*time.Millisecond, 2*time.Millisecond
	os.Exit(m.Run())
}

// behaviour is what a container of an image does once started.
type behaviour struct {
	health string // healthcheck state, "" without a healthcheck
	exit   int    // exit code after a few inspects, -1 to keep running
	prints string // healthcheck output, with the container's environment
}

type engineContainer struct {
	id, name   string
	state      container.ContainerState
	exit       int
	polls      int
	image      string // image ID
	Config     container.Config
	HostConfig container.HostConfig
	mounts     []container.MountPoint
	// startError is what Docker keeps of a failed start.
	startError       string
	created, started time.Time
}

// engine is a Docker daemon whose containers act by their image, and
// which refuses to join the network of a container that isn't running.
type engine struct {
	mu         sync.Mutex
	next       int
	images     map[string]behaviour
	imageIDs   map[string]string // overrides the ID of a tag
	failCreate string            // name that can't be created
	goneOnStop string            // container someone else removes while it stops
	containers []*engineContainer
	events     []string
	// dieAfter is the call, as step names it, after which the daemon is
	// unreachable until revive, like for a process killed at that point.
	dieAfter string
	dead     bool
	// keep is a container that can't be removed.
	keep string
	// exitOnStart is how many starts end with the container stopped again.
	exitOnStart int
}

func newEngine(images map[string]behaviour) *engine { return &engine{images: images} }

func (e *engine) imageID(ref string) string {
	if id, ok := e.imageIDs[ref]; ok {
		return id
	}
	return "sha256:" + ref
}

func (e *engine) service(t *testing.T) *Service {
	t.Helper()
	return NewService(docker.Wrap(fakeClient(t, e)), nil)
}

// take returns the events since the last call.
func (e *engine) take() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := e.events
	e.events = nil
	return out
}

func (e *engine) find(ref string) *engineContainer {
	for _, c := range e.containers {
		if c.id == ref || c.name == ref {
			return c
		}
	}
	return nil
}

func (e *engine) get(t *testing.T, name string) engineContainer {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	c := e.find(name)
	if c == nil {
		t.Fatalf("no container %s", name)
	}
	return *c
}

func (e *engine) exited(t *testing.T, name string, code int) {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	c := e.find(name)
	if c == nil {
		t.Fatalf("no container %s", name)
	}
	c.state, c.exit = container.StateExited, code
}

// step names a changing container call, such as "remove demo-web-1" or
// "create demo-web-1 (parked)".
func (e *engine) step(r *http.Request) string {
	_, path, _ := strings.Cut(r.URL.Path, "/containers/")
	ref, action, _ := strings.Cut(path, "/")
	name := r.URL.Query().Get("name")
	switch {
	case r.Method == http.MethodGet:
		return ""
	case r.Method == http.MethodDelete:
		action = "remove"
	case path == "create":
		action = "create"
	}
	if c := e.find(ref); c != nil {
		name = c.name
	}
	name, _, parked := strings.Cut(name, parkedInfix)
	if parked {
		name += " (parked)"
	}
	return action + " " + name
}

func (e *engine) revive() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.dead, e.dieAfter = false, ""
}

func (e *engine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	dead, dies := e.dead, e.dieAfter != "" && e.step(r) == e.dieAfter
	e.mu.Unlock()
	if !dead {
		e.serve(w, r)
	}
	if dies {
		e.mu.Lock()
		e.dead = true
		e.mu.Unlock()
	}
	if dead || dies {
		panic(http.ErrAbortHandler)
	}
}

func (e *engine) serve(w http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	defer e.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	reply := func(code int, v any) {
		w.WriteHeader(code)
		if v != nil {
			_ = json.NewEncoder(w).Encode(v)
		}
	}
	fail := func(code int, msg string) { reply(code, map[string]string{"message": msg}) }
	if _, rest, ok := strings.Cut(r.URL.Path, "/images/"); ok {
		image := strings.TrimSuffix(rest, "/json")
		b, ok := e.images[image]
		if !ok {
			fail(http.StatusNotFound, "No such image: "+image)
			return
		}
		cfg := map[string]any{}
		if b.health != "" {
			cfg["Healthcheck"] = map[string]any{"Test": []string{"CMD", "check"}, "Interval": 1000000, "Retries": 1}
		}
		reply(http.StatusOK, map[string]any{"Id": e.imageID(image), "Config": cfg})
		return
	}
	if _, rest, ok := strings.Cut(r.URL.Path, "/networks"); ok {
		switch rest {
		case "/create":
			e.events = append(e.events, "network")
			reply(http.StatusCreated, map[string]string{"Id": "net"})
		default:
			fail(http.StatusNotFound, "no such network")
		}
		return
	}
	_, path, _ := strings.Cut(r.URL.Path, "/containers/")
	if path == "json" {
		out := []map[string]any{}
		for _, c := range e.containers {
			status := "Up 2 minutes"
			if c.state == container.StateExited {
				status = fmt.Sprintf("Exited (%d) 2 minutes ago", c.exit)
			}
			out = append(out, map[string]any{"Id": c.id, "Names": []string{"/" + c.name}, "Labels": c.Config.Labels,
				"Image": c.Config.Image, "State": c.state, "Status": status, "Mounts": c.mounts,
				"HostConfig": map[string]any{"NetworkMode": c.HostConfig.NetworkMode}})
		}
		reply(http.StatusOK, out)
		return
	}
	if path == "create" {
		c := &engineContainer{name: r.URL.Query().Get("name"), state: container.StateCreated, created: time.Now()}
		var body struct {
			container.Config
			HostConfig container.HostConfig
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			fail(http.StatusBadRequest, err.Error())
			return
		}
		c.Config, c.HostConfig = body.Config, body.HostConfig
		c.image = e.imageID(c.Config.Image)
		if c.name == e.failCreate {
			fail(http.StatusInternalServerError, "boom")
			return
		}
		if e.find(c.name) != nil {
			fail(http.StatusConflict, "name in use")
			return
		}
		if ref, ok := strings.CutPrefix(string(c.HostConfig.NetworkMode), "container:"); ok {
			if e.find(ref) == nil {
				fail(http.StatusNotFound, "No such container: "+ref)
				return
			}
			if c.Config.Hostname != "" || len(c.Config.ExposedPorts) > 0 {
				fail(http.StatusBadRequest, "conflicting options")
				return
			}
		} else if strings.HasPrefix(string(c.HostConfig.NetworkMode), "service:") {
			fail(http.StatusBadRequest, "invalid network mode")
			return
		}
		e.next++
		c.id = fmt.Sprintf("%064d", e.next)
		for i, m := range c.HostConfig.Mounts {
			if m.Type == mount.TypeVolume {
				name := cmp.Or(m.Source, fmt.Sprintf("%032d%032d", e.next, i))
				c.mounts = append(c.mounts, container.MountPoint{Type: m.Type, Name: name, Destination: m.Target, RW: !m.ReadOnly})
			}
		}
		e.containers = append(e.containers, c)
		reply(http.StatusCreated, map[string]string{"Id": c.id})
		return
	}
	ref, action, _ := strings.Cut(path, "/")
	c := e.find(ref)
	if c == nil {
		fail(http.StatusNotFound, "No such container: "+ref)
		return
	}
	b := e.images[c.Config.Image]
	switch {
	case r.Method == http.MethodDelete && c.id == e.keep:
		fail(http.StatusInternalServerError, "device or resource busy")
	case r.Method == http.MethodDelete:
		name, _, parked := strings.Cut(c.name, parkedInfix)
		if parked {
			name += " (parked)"
		}
		e.events = append(e.events, "remove "+name)
		e.containers = slices.DeleteFunc(e.containers, func(x *engineContainer) bool { return x == c })
		reply(http.StatusNoContent, nil)
	case action == "start" || action == "restart":
		e.events = append(e.events, action+" "+c.name)
		c.state, c.polls, c.started = container.StateRunning, 0, time.Now()
		if e.exitOnStart > 0 {
			e.exitOnStart--
			c.state = container.StateExited
		}
		reply(http.StatusNoContent, nil)
	case action == "stop":
		if c.state == container.StateRunning {
			c.state = container.StateExited
		}
		if strings.HasPrefix(c.name, e.goneOnStop+parkedInfix) {
			e.containers = slices.DeleteFunc(e.containers, func(x *engineContainer) bool { return x == c })
		}
		reply(http.StatusNoContent, nil)
	case action == "rename":
		c.name = r.URL.Query().Get("name")
		reply(http.StatusNoContent, nil)
	case action == "json":
		if c.polls++; c.polls > 3 && c.state == container.StateRunning && b.exit >= 0 {
			c.state, c.exit = container.StateExited, b.exit
		}
		st := map[string]any{"Status": c.state, "Running": c.state == container.StateRunning, "ExitCode": c.exit,
			"Error": c.startError, "StartedAt": c.started.Format(time.RFC3339Nano)}
		cfg := c.Config
		hc := cfg.Healthcheck
		if hc == nil && b.health != "" {
			hc = &container.HealthConfig{Test: []string{"CMD", "check"}, Interval: time.Millisecond, Retries: 1}
		}
		if hc != nil {
			cfg.Healthcheck = hc
			health := "starting"
			if c.polls > 2 {
				health = b.health
			}
			st["Health"] = map[string]any{"Status": health, "Log": []any{map[string]any{"Output": b.prints + strings.Join(cfg.Env, " ")}}}
		}
		// Like Docker, which shows the owner's name in a shared network.
		if c.HostConfig.NetworkMode.IsContainer() {
			cfg.Hostname = "owner"
		}
		reply(http.StatusOK, map[string]any{"Id": c.id, "Created": c.created.Format(time.RFC3339Nano), "Name": "/" + c.name, "Image": c.image, "State": st, "Config": cfg, "HostConfig": c.HostConfig, "Mounts": c.mounts})
	default:
		fail(http.StatusNotFound, "not found")
	}
}

func project(t *testing.T, yaml string) *composetypes.Project {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	proj, err := LoadProject(context.Background(), dir, "demo", "")
	if err != nil {
		t.Fatal(err)
	}
	return proj
}

var testImages = map[string]behaviour{
	"postgres": {health: "healthy", exit: -1},
	"sick":     {health: "unhealthy", exit: -1},
	"app":      {exit: -1},
	"job":      {exit: 0},
	"badjob":   {exit: 3},
}

func starts(events []string) []string {
	var out []string
	for _, e := range events {
		if n, ok := strings.CutPrefix(e, "start "); ok {
			out = append(out, n)
		}
	}
	return out
}

const issueStack = `services:
  api:
    image: app
    depends_on:
      postgres:
        condition: service_healthy
  postgres:
    image: postgres
    healthcheck: {test: [CMD, pg_isready], interval: 1s, retries: 2}
  web:
    image: app
    depends_on: [api]
`

func TestDeployFollowsDependsOn(t *testing.T) {
	e := newEngine(testImages)
	s := e.service(t)
	ctx := context.Background()
	want := []string{"demo-postgres-1", "demo-api-1", "demo-web-1"}
	for _, run := range []string{"first deploy", "redeploy"} {
		if _, err := s.DeployProject(ctx, project(t, issueStack)); err != nil {
			t.Fatalf("%s: %v", run, err)
		}
		if got := starts(e.take()); !slices.Equal(got, want) {
			t.Errorf("%s started %v, want %v", run, got, want)
		}
	}
	if err := s.Stop(ctx, "demo"); err != nil {
		t.Fatal(err)
	}
	if got, want := e.take(), []string{"remove demo-web-1", "remove demo-api-1", "remove demo-postgres-1"}; !slices.Equal(got, want) {
		t.Errorf("stop: %v, want %v", got, want)
	}
}

func TestDeployConditions(t *testing.T) {
	dep := func(image, condition, extra string) string {
		return "services:\n  api:\n    image: app\n    depends_on:\n      dep: {condition: " + condition + extra + "}\n  dep:\n    image: " + image + "\n"
	}
	tests := []struct {
		name, yaml  string
		wantStarts  []string
		wantErr     string
		wantWarning string
	}{
		{name: "healthcheck of the image", yaml: dep("postgres", "service_healthy", ""), wantStarts: []string{"demo-dep-1", "demo-api-1"}},
		{name: "unhealthy", yaml: dep("sick", "service_healthy", ""), wantStarts: []string{"demo-dep-1"}, wantErr: "service dep: demo-dep-1 did not become ready: container became unhealthy"},
		{name: "unhealthy, optional", yaml: dep("sick", "service_healthy", ", required: false"), wantStarts: []string{"demo-dep-1", "demo-api-1"}, wantWarning: "service dep: demo-dep-1 did not become ready"},
		{name: "no healthcheck", yaml: dep("app", "service_healthy", ""), wantErr: "service api waits until dep is healthy, but dep has no healthcheck"},
		{name: "no healthcheck, optional", yaml: dep("app", "service_healthy", ", required: false"), wantStarts: []string{"demo-dep-1", "demo-api-1"}, wantWarning: "service api depends on dep: it has no healthcheck"},
		{name: "job succeeds", yaml: dep("job", "service_completed_successfully", ""), wantStarts: []string{"demo-dep-1", "demo-api-1"}},
		{name: "job fails", yaml: dep("badjob", "service_completed_successfully", ""), wantStarts: []string{"demo-dep-1"}, wantErr: "service dep: demo-dep-1 did not become ready: it exited with code 3"},
		{name: "job fails, optional", yaml: dep("badjob", "service_completed_successfully", ", required: false"), wantStarts: []string{"demo-dep-1", "demo-api-1"}, wantWarning: "it exited with code 3"},
		{name: "started", yaml: dep("app", "service_started", ""), wantStarts: []string{"demo-dep-1", "demo-api-1"}},
		{name: "optional and behind a profile", yaml: dep("app", "service_started", ", required: false") + "    profiles: [debug]\n", wantStarts: []string{"demo-api-1"}, wantWarning: "service api depends on dep, which is not deployed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEngine(testImages)
			res, err := e.service(t).DeployProject(context.Background(), project(t, tt.yaml))
			if tt.wantErr == "" && err != nil || tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("err = %v, want %q", err, tt.wantErr)
			}
			events := e.take()
			if got := starts(events); !slices.Equal(got, tt.wantStarts) {
				t.Errorf("started %v, want %v", got, tt.wantStarts)
			}
			if tt.wantStarts == nil && len(events) > 0 {
				t.Errorf("a refused deploy changed something: %v", events)
			}
			if tt.wantWarning != "" && !strings.Contains(strings.Join(res.Warnings, "\n"), tt.wantWarning) {
				t.Errorf("warnings = %q, want %q", res.Warnings, tt.wantWarning)
			}
			if tt.wantWarning == "" && err == nil && len(res.Warnings) > 0 {
				t.Errorf("warnings = %q", res.Warnings)
			}
		})
	}
}

func TestCheckProjectRefuses(t *testing.T) {
	svc := func(name string, f func(*composetypes.ServiceConfig)) composetypes.ServiceConfig {
		s := composetypes.ServiceConfig{Name: name}
		s.Image = "app"
		f(&s)
		return s
	}
	on := func(dep, cond string) func(*composetypes.ServiceConfig) {
		return func(s *composetypes.ServiceConfig) {
			s.DependsOn = composetypes.DependsOnConfig{dep: {Condition: cond, Required: true}}
		}
	}
	plain := func(*composetypes.ServiceConfig) {}
	tests := []struct {
		name string
		a, b composetypes.ServiceConfig
		want string
	}{
		{"circle", svc("a", on("b", "")), svc("b", on("a", "")), "services depend on each other in a circle: a, b"},
		{"unknown service", svc("a", on("c", "")), svc("b", plain), "service a depends on c, which is not a service of this stack"},
		{"unknown condition", svc("a", on("b", "service_bored")), svc("b", plain), `unknown depends_on condition "service_bored"`},
		{"never finishes", svc("a", on("b", "service_completed_successfully")), svc("b", func(s *composetypes.ServiceConfig) { s.Restart = "always" }), "b has restart: always and never finishes"},
		{"no image", svc("a", func(s *composetypes.ServiceConfig) { s.Image = "" }), svc("b", plain), "service a: image is required"},
		{"own network", svc("a", func(s *composetypes.ServiceConfig) { s.NetworkMode = "service:a" }), svc("b", plain), "circle"},
		{"ports", svc("a", func(s *composetypes.ServiceConfig) {
			s.NetworkMode, s.Ports = "service:b", []composetypes.ServicePortConfig{{Target: 80}}
		}), svc("b", plain), "ports can't be combined with network_mode: service:b"},
		{"networks", svc("a", func(s *composetypes.ServiceConfig) {
			s.NetworkMode, s.Networks = "container:x", map[string]*composetypes.ServiceNetworkConfig{"n": nil}
		}), svc("b", plain), "networks can't be combined with network_mode: container:x"},
		{"hostname", svc("a", func(s *composetypes.ServiceConfig) { s.NetworkMode, s.Hostname = "service:b", "h" }), svc("b", plain), "hostname can't be combined"},
		{"no container name", svc("a", func(s *composetypes.ServiceConfig) { s.NetworkMode = "container:" }), svc("b", plain), "needs a container name"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			proj := &composetypes.Project{Name: "demo", Services: composetypes.Services{"a": tt.a, "b": tt.b}}
			e := newEngine(testImages)
			_, err := e.service(t).DeployProject(context.Background(), proj)
			if err == nil || !strings.Contains(err.Error(), tt.want) || !strings.HasPrefix(err.Error(), ErrNotDeployable.Error()) {
				t.Fatalf("err = %v, want %q", err, tt.want)
			}
			if events := e.take(); len(events) > 0 {
				t.Fatalf("changed something: %v", events)
			}
		})
	}
}

const sharedStack = `services:
  app:
    image: app
    network_mode: service:vpn
    environment: {A: "1"}
  proxy:
    image: app
    depends_on:
      vpn: {condition: service_started, restart: true}
  other:
    image: app
    depends_on: [vpn]
  vpn:
    image: app
`

func TestSharedNetwork(t *testing.T) {
	e := newEngine(testImages)
	s := e.service(t)
	ctx := context.Background()
	proj := project(t, sharedStack)
	inVPN := func(step string) {
		t.Helper()
		if got, want := string(e.get(t, "demo-app-1").HostConfig.NetworkMode), "container:"+e.get(t, "demo-vpn-1").id; got != want {
			t.Errorf("%s: network mode = %s, want %s", step, got, want)
		}
	}
	for _, step := range []string{"deploy", "redeploy"} {
		if _, err := s.DeployProject(ctx, proj); err != nil {
			t.Fatal(err)
		}
		inVPN(step)
	}
	e.take()

	// The file changes without a deploy: the renewed container keeps what it ran with.
	edited := project(t, strings.Replace(sharedStack, `A: "1"`, `A: "2"`, 1))
	for _, order := range []UpdateOrder{OrderStopFirst, OrderStartFirst} {
		if _, err := s.RollingReplace(ctx, edited, "vpn", RollingOptions{Order: order}); err != nil {
			t.Fatal(err)
		}
		inVPN(string(order))
		if env := e.get(t, "demo-app-1").Config.Env; !slices.Equal(env, []string{"A=1"}) {
			t.Errorf("%s: env = %v", order, env)
		}
		events := strings.Join(e.take(), ", ")
		if !strings.Contains(events, "start demo-app-1, remove demo-app-1 (parked), restart demo-proxy-1") || strings.Contains(events, "demo-other-1") {
			t.Errorf("%s: events = %s", order, events)
		}
	}

	if _, err := s.ScaleService(ctx, proj, "vpn", 2); err != nil {
		t.Fatal(err)
	}
	if got := e.take(); !slices.Equal(got, []string{"start demo-vpn-2"}) {
		t.Errorf("scale up touched dependents: %v", got)
	}
	if _, err := s.ScaleService(ctx, proj, "vpn", 0); err == nil || !strings.Contains(err.Error(), "app uses its network") {
		t.Errorf("scale to 0: %v", err)
	}
	if _, err := s.ScaleService(ctx, proj, "vpn", 1); err != nil {
		t.Fatal(err)
	}
	e.take()
	e.exited(t, "demo-vpn-1", 137)
	if _, err := s.ScaleService(ctx, proj, "vpn", 1); err != nil {
		t.Fatal(err)
	}
	inVPN("scale that replaces a dead container")
}

func TestRenewKeepsImageAndContainer(t *testing.T) {
	setup := func(t *testing.T) (*engine, *Service, *composetypes.Project) {
		images := map[string]behaviour{"app": {exit: -1}, "sha256:app": {exit: -1}}
		e := newEngine(images)
		s := e.service(t)
		proj := project(t, sharedStack)
		if _, err := s.DeployProject(t.Context(), proj); err != nil {
			t.Fatal(err)
		}
		return e, s, proj
	}
	t.Run("tag moved since the deploy", func(t *testing.T) {
		e, s, proj := setup(t)
		e.imageIDs = map[string]string{"app": "sha256:newer"}
		if _, err := s.RollingReplace(t.Context(), proj, "vpn", RollingOptions{}); err != nil {
			t.Fatal(err)
		}
		if got := e.get(t, "demo-app-1").Config.Image; got != "sha256:app" {
			t.Errorf("image = %s, want the one it ran", got)
		}
	})
	t.Run("stack stopped meanwhile", func(t *testing.T) {
		e, s, proj := setup(t)
		e.goneOnStop = "demo-app-1"
		if _, err := s.RollingReplace(t.Context(), proj, "vpn", RollingOptions{}); err == nil || !strings.Contains(err.Error(), "removed meanwhile") {
			t.Fatalf("err = %v", err)
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		if e.find("demo-app-1") != nil {
			t.Error("the container outlives the stop")
		}
	})
	t.Run("create fails", func(t *testing.T) {
		e, s, proj := setup(t)
		old := e.get(t, "demo-app-1").id
		e.failCreate = "demo-app-1"
		res, err := s.RollingReplace(t.Context(), proj, "vpn", RollingOptions{})
		if err == nil || !strings.Contains(err.Error(), "service app depends on vpn and could not be restarted") || len(res.Errors) != 1 {
			t.Fatalf("err = %v, result = %+v", err, res)
		}
		if got := e.get(t, "demo-app-1").id; got != old {
			t.Error("the old container is gone")
		}
	})
}

// A dependent is restarted with the environment it was deployed with, which
// the stack may have changed since.
func TestRenewHidesTheOldEnvironment(t *testing.T) {
	stack := func(password string) *composetypes.Project {
		return project(t, `services:
  db: {image: app}
  web:
    image: app
    environment: {PW: `+password+`}
    healthcheck: {test: [CMD, x], interval: 1s, retries: 1}
    depends_on: {db: {condition: service_started, restart: true}}
`)
	}
	images := map[string]behaviour{"app": {health: "healthy", exit: -1}}
	e := newEngine(images)
	s := e.service(t)
	if _, err := s.DeployProject(t.Context(), stack("hunter2-old")); err != nil {
		t.Fatal(err)
	}
	cli := fakeClient(t, e)
	proj := stack("hunter2-new")
	d, err := FindDependents(t.Context(), cli, proj, "db")
	if err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	images["app"] = behaviour{health: "unhealthy", exit: -1, prints: "login failed: "}
	e.mu.Unlock()
	err = d.Renew(t.Context(), cli)
	if err == nil || strings.Contains(err.Error(), "hunter2") || !strings.Contains(err.Error(), "login failed: PW=********") {
		t.Errorf("err = %v", err)
	}
}

func TestRenewSkipsStoppedContainers(t *testing.T) {
	e := newEngine(testImages)
	s := e.service(t)
	ctx := context.Background()
	proj := project(t, sharedStack)
	if _, err := s.DeployProject(ctx, proj); err != nil {
		t.Fatal(err)
	}
	e.exited(t, "demo-app-1", 0)
	e.exited(t, "demo-proxy-1", 0)
	e.take()
	if _, err := s.RollingReplace(ctx, proj, "vpn", RollingOptions{}); err != nil {
		t.Fatal(err)
	}
	if got, want := e.take(), []string{"remove demo-vpn-1", "start demo-vpn-1"}; !slices.Equal(got, want) {
		t.Errorf("events = %v, want %v", got, want)
	}
}

func TestFailedRolloutStillRenewsDependents(t *testing.T) {
	e := newEngine(testImages)
	s := e.service(t)
	ctx := context.Background()
	if _, err := s.DeployProject(ctx, project(t, sharedStack)); err != nil {
		t.Fatal(err)
	}
	sick := project(t, strings.Replace(sharedStack, "  vpn:\n    image: app\n", "  vpn:\n    image: sick\n    healthcheck: {test: [CMD, x], interval: 1s, retries: 1}\n", 1))
	if _, err := s.RollingReplace(ctx, sick, "vpn", RollingOptions{FailureAction: FailurePause}); err == nil {
		t.Fatal("rollout to an unhealthy image succeeded")
	}
	if got, want := string(e.get(t, "demo-app-1").HostConfig.NetworkMode), "container:"+e.get(t, "demo-vpn-1").id; got != want {
		t.Errorf("network mode = %s, want %s", got, want)
	}
}

func TestScaleAndRollingWaitForDependencies(t *testing.T) {
	ops := map[string]func(*Service, *composetypes.Project) error{
		"scale": func(s *Service, p *composetypes.Project) error {
			_, err := s.ScaleService(context.Background(), p, "api", 2)
			return err
		},
		"rolling": func(s *Service, p *composetypes.Project) error {
			_, err := s.RollingReplace(context.Background(), p, "api", RollingOptions{})
			return err
		},
	}
	const jobStack = "services:\n  api:\n    image: app\n    depends_on:\n      migrate: {condition: service_completed_successfully}\n  migrate:\n    image: job\n"
	tests := []struct {
		name, yaml string
		change     func(*testing.T, *engine)
		wantErr    string
	}{
		{"dependency healthy", issueStack, func(*testing.T, *engine) {}, ""},
		{"dependency stopped", issueStack, func(t *testing.T, e *engine) { e.exited(t, "demo-postgres-1", 0) }, "service api depends on postgres: it is not running"},
		{"job finished", jobStack, func(*testing.T, *engine) {}, ""},
		{"job failed since", jobStack, func(t *testing.T, e *engine) { e.exited(t, "demo-migrate-1", 1) }, "service api depends on migrate: it exited with code 1"},
		{"finished job pruned", jobStack, func(_ *testing.T, e *engine) {
			e.containers = slices.DeleteFunc(e.containers, func(c *engineContainer) bool { return c.name == "demo-migrate-1" })
		}, ""},
	}
	for _, tt := range tests {
		for op, run := range ops {
			t.Run(tt.name+"/"+op, func(t *testing.T) {
				e := newEngine(testImages)
				s := e.service(t)
				proj := project(t, tt.yaml)
				if _, err := s.DeployProject(t.Context(), proj); err != nil {
					t.Fatal(err)
				}
				tt.change(t, e)
				e.take()
				err := run(s, proj)
				if tt.wantErr == "" {
					if err != nil {
						t.Fatal(err)
					}
					return
				}
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				if events := e.take(); len(events) > 0 {
					t.Errorf("changed something: %v", events)
				}
			})
		}
	}
}

func TestWaitFinishedTimesOut(t *testing.T) {
	e := newEngine(testImages)
	cli := fakeClient(t, e)
	e.containers = []*engineContainer{{id: "x", name: "x", state: container.StateRunning, Config: container.Config{Image: "app"}}}
	if err := waitFinished(context.Background(), cli, "x", 10*time.Millisecond); err == nil || !strings.Contains(err.Error(), "did not finish") {
		t.Fatalf("err = %v", err)
	}
}

func TestStatusCompleted(t *testing.T) {
	e := newEngine(testImages)
	s := e.service(t)
	ctx := context.Background()
	yaml := "services:\n  api:\n    image: app\n    depends_on:\n      migrate: {condition: service_completed_successfully}\n  migrate:\n    image: job\n  web:\n    image: app\n"
	if _, err := s.DeployProject(ctx, project(t, yaml)); err != nil {
		t.Fatal(err)
	}
	settled := func() bool {
		t.Helper()
		st, err := s.Status(ctx, "demo")
		if err != nil {
			t.Fatal(err)
		}
		return Settled(st)
	}
	if !settled() {
		t.Error("a finished job counts as down")
	}
	e.exited(t, "demo-web-1", 0)
	if settled() {
		t.Error("a stopped service counts as finished")
	}
	if Settled(nil) {
		t.Error("a stack without containers counts as running")
	}
}

func TestSortForStop(t *testing.T) {
	c := func(service, deps string) container.Summary {
		return container.Summary{Labels: map[string]string{LabelService: service, LabelDependsOn: deps}}
	}
	cs := []container.Summary{c("db", ""), c("api", "db:service_healthy:false,cache:service_started:true"), c("cache", "db"),
		c("x", "y:service_started:false"), c("y", "x:service_started:false"), c("web", "api:service_started:false,gone:service_started:false")}
	sortForStop(cs)
	pos := map[string]int{}
	for i, x := range cs {
		pos[x.Labels[LabelService]] = i
	}
	if pos["web"] >= pos["api"] || pos["api"] >= pos["cache"] || pos["cache"] >= pos["db"] {
		t.Errorf("order = %v", pos)
	}
}

func TestRestartPolicy(t *testing.T) {
	tests := []struct {
		in      string
		want    container.RestartPolicy
		wantErr bool
	}{
		{in: ""},
		{in: "always", want: container.RestartPolicy{Name: "always"}},
		{in: "on-failure:3", want: container.RestartPolicy{Name: "on-failure", MaximumRetryCount: 3}},
		{in: "always:3", wantErr: true},
		{in: "on-failure:x", wantErr: true},
	}
	for _, tt := range tests {
		got, err := restartPolicy(tt.in)
		if (err != nil) != tt.wantErr || err == nil && got != tt.want {
			t.Errorf("restartPolicy(%q) = %+v, %v", tt.in, got, err)
		}
	}
}
