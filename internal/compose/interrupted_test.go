package compose

import (
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
)

const swapStack = `services:
  web:
    image: app
    volumes: ["/data"]
`

func (e *engine) names() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []string
	for _, c := range e.containers {
		out = append(out, c.name)
	}
	return out
}

// A redeploy dies after each call of the container swap; resolving it
// leaves one running container that still has the anonymous volume.
func TestRedeployKilledHalfWay(t *testing.T) {
	for dieAfter, want := range map[string]string{
		"create demo-web-1 (parked)": SwapUndone,
		"stop demo-web-1":            SwapUndone,
		"remove demo-web-1":          SwapFinished,
		"rename demo-web-1 (parked)": SwapFinished,
	} {
		t.Run(dieAfter, func(t *testing.T) {
			e := newEngine(testImages)
			s := e.service(t)
			proj := project(t, swapStack)
			if _, err := s.DeployProject(t.Context(), proj); err != nil {
				t.Fatal(err)
			}
			old := e.get(t, "demo-web-1")
			e.dieAfter = dieAfter
			if _, err := s.DeployProject(t.Context(), proj); err == nil {
				t.Fatal("the redeploy did not notice the crash")
			}
			e.revive()

			if st, err := s.Status(t.Context(), "demo"); err != nil || len(st) != 1 {
				t.Errorf("status = %+v, %v, want one entry", st, err)
			}
			if c, err := s.CheckScale(t.Context(), proj, "web"); err != nil || c.CurrentReplicas != 1 {
				t.Errorf("scale = %+v, %v, want one replica", c, err)
			}
			got, err := s.ResolveInterrupted(t.Context(), "demo")
			if err != nil || !slices.Equal(got, []InterruptedSwap{{Service: "web", Container: "demo-web-1", Outcome: want}}) {
				t.Fatalf("resolved %+v, %v, want %s", got, err, want)
			}
			check := func(when string) engineContainer {
				t.Helper()
				if names := e.names(); !slices.Equal(names, []string{"demo-web-1"}) {
					t.Fatalf("%s: containers = %v", when, names)
				}
				c := e.get(t, "demo-web-1")
				if c.state != container.StateRunning || len(c.mounts) != 1 || c.mounts[0].Name != old.mounts[0].Name {
					t.Errorf("%s: state %s, mounts %v, want running with volume %s", when, c.state, c.mounts, old.mounts[0].Name)
				}
				return c
			}
			if c := check("resolved"); (c.id == old.id) != (want == SwapUndone) {
				t.Errorf("container %s, old %s, want %s", c.id, old.id, want)
			}
			if got, err := s.ResolveInterrupted(t.Context(), "demo"); err != nil || len(got) != 0 {
				t.Errorf("second look resolved %+v, %v", got, err)
			}
			if _, err := s.DeployProject(t.Context(), proj); err != nil {
				t.Fatal(err)
			}
			check("deployed again")
		})
	}
}

var swapVolume = strings.Repeat("a", 64)

// put adds a container as a crash could have left it. mark is the content
// of LabelSwap: the parked name, then the containers it replaces.
func (e *engine) put(id, name, stack string, state container.ContainerState, volume string, mark ...string) {
	c := &engineContainer{id: id, name: name, state: state, created: time.Now()}
	c.Config = container.Config{Image: "app", Labels: map[string]string{LabelProject: stack, LabelService: "web"}}
	if len(mark) > 0 {
		c.Config.Labels[LabelSwap] = strings.Join(mark, " ")
	}
	if volume != "" {
		c.HostConfig.Mounts = []mount.Mount{{Type: mount.TypeVolume, Source: volume, Target: "/data"}}
		c.mounts = []container.MountPoint{{Type: mount.TypeVolume, Name: volume, Destination: "/data"}}
	}
	e.containers = append(e.containers, c)
}

const swapParked = "demo-web-1" + parkedInfix + "1700000000"

func TestInterruptedSwapIsLeftAlone(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(e *engine)
		wantErr string
	}{
		{"an image update parked the old container", func(e *engine) {
			e.put("new", "demo-web-1", "demo", container.StateRunning, swapVolume)
			e.put("old", "demo-web-1"+parkedInfix+"1700000099", "demo", container.StateExited, swapVolume, swapParked, "gone")
		}, ""},
		{"no marker, only the name", func(e *engine) {
			e.put("new", "demo-web-1", "demo", container.StateRunning, "")
			e.put("p", swapParked, "demo", container.StateCreated, swapVolume)
		}, ""},
		{"finished swap", func(e *engine) {
			e.put("new", "demo-web-1", "demo", container.StateExited, swapVolume, swapParked, "gone")
		}, ""},
		{"the name went to a container without the volume", func(e *engine) {
			e.put("other", "demo-web-1", "demo", container.StateRunning, "")
			e.put("p", swapParked, "demo", container.StateCreated, swapVolume, swapParked, "gone")
		}, "can't be confirmed"},
		{"it names a container of another stack", func(e *engine) {
			e.put("victim", "shop-web-1", "shop", container.StateRunning, "")
			e.put("p", swapParked, "demo", container.StateCreated, swapVolume, swapParked, "gone", "victim")
		}, "doesn't belong to this service"},
		{"someone started it", func(e *engine) {
			e.put("old", "demo-web-1", "demo", container.StateRunning, swapVolume)
			e.put("p", swapParked, "demo", container.StateRunning, swapVolume, swapParked, "old+")
		}, "started by hand"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEngine(testImages)
			tt.setup(e)
			before := e.names()
			got, err := e.service(t).ResolveInterrupted(t.Context(), "demo")
			if err != nil {
				t.Fatal(err)
			}
			if tt.wantErr == "" && len(got) != 0 {
				t.Errorf("resolved %+v", got)
			}
			if tt.wantErr != "" && (len(got) != 1 || got[0].Outcome != "" || !strings.Contains(got[0].Error, tt.wantErr)) {
				t.Errorf("got %+v, want error %q", got, tt.wantErr)
			}
			if ev := e.take(); len(ev) != 0 || !slices.Equal(e.names(), before) {
				t.Errorf("changed something: %v, containers %v", ev, e.names())
			}
		})
	}
}

// A marker that names another stack's container must not start it.
func TestUndoneSwapStartsOnlyItsOwn(t *testing.T) {
	e := newEngine(testImages)
	e.put("victim", "shop-web-1", "shop", container.StateExited, "")
	e.put("p", swapParked, "demo", container.StateCreated, "", swapParked, "victim+")
	got, err := e.service(t).ResolveInterrupted(t.Context(), "demo")
	if err != nil || len(got) != 1 || got[0].Outcome != SwapUndone || got[0].Error == "" {
		t.Fatalf("got %+v, %v", got, err)
	}
	if c := e.get(t, "shop-web-1"); c.state != container.StateExited {
		t.Errorf("the other stack's container is %s", c.state)
	}
}

func TestRunningSwapIsNotInterrupted(t *testing.T) {
	e := newEngine(testImages)
	e.put("old", "demo-web-1", "demo", container.StateRunning, swapVolume)
	e.put("p", swapParked, "demo", container.StateCreated, swapVolume, swapParked, "old+")
	mu := swapLock("demo-web-1")
	mu.Lock()
	defer mu.Unlock()
	if got, err := e.service(t).ResolveInterrupted(t.Context(), "demo"); err != nil || len(got) != 1 || got[0].Outcome != SwapSkipped {
		t.Errorf("resolved %+v, %v", got, err)
	}
	if n := e.names(); len(n) != 2 {
		t.Errorf("containers = %v", n)
	}
}

// Docker died while it removed the old container, which can't start again.
func TestInterruptedWhileRemoving(t *testing.T) {
	e := newEngine(testImages)
	e.put("old", "demo-web-1", "demo", container.StateRemoving, swapVolume)
	e.put("p", swapParked, "demo", container.StateCreated, swapVolume, swapParked, "old+")
	got, err := e.service(t).ResolveInterrupted(t.Context(), "demo")
	if err != nil || len(got) != 1 || got[0].Outcome != SwapFinished {
		t.Fatalf("got %+v, %v", got, err)
	}
	if c := e.get(t, "demo-web-1"); c.id != "p" || c.state != container.StateRunning || len(e.names()) != 1 {
		t.Errorf("container %s is %s, all: %v", c.id, c.state, e.names())
	}
}

// The swap goes on between the list and the look at the container, like a
// deploy on an agent whose connection broke.
func TestSwapFinishedMeanwhile(t *testing.T) {
	e := newEngine(testImages)
	e.put("p", "demo-web-1", "demo", container.StateRunning, swapVolume, swapParked, "gone+")
	m, _ := parseSwapMark(map[string]string{LabelSwap: swapParked + " gone+"})
	outcome, err := resolveSwap(t.Context(), e.service(t).docker.Raw(), "p", m)
	if outcome != "" || err != nil || len(e.names()) != 1 || len(e.take()) != 0 {
		t.Errorf("outcome %q, %v, containers %v", outcome, err, e.names())
	}
}

// Several resolvers for one leftover: one resolves it, and the container
// with the volume stays.
func TestConcurrentResolvers(t *testing.T) {
	e := newEngine(testImages)
	e.put("p", swapParked, "demo", container.StateCreated, swapVolume, swapParked, "gone+")
	s := e.service(t)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if got, err := s.ResolveInterrupted(t.Context(), "demo"); err != nil || len(got) > 1 || (len(got) == 1 && got[0].Error != "") {
				t.Errorf("got %+v, %v", got, err)
			}
		})
	}
	wg.Wait()
	if c := e.get(t, "demo-web-1"); c.id != "p" || c.state != container.StateRunning {
		t.Errorf("container %s is %s", c.id, c.state)
	}
}

// The old container still runs but got the stop signal before the crash.
func TestUndoneSwapRestartsRunningContainer(t *testing.T) {
	e := newEngine(testImages)
	e.put("old", "demo-web-1", "demo", container.StateRunning, swapVolume)
	e.put("p", swapParked, "demo", container.StateCreated, swapVolume, swapParked, "old+")
	if got, err := e.service(t).ResolveInterrupted(t.Context(), "demo"); err != nil || len(got) != 1 || got[0].Outcome != SwapUndone {
		t.Fatalf("got %+v, %v", got, err)
	}
	if ev := e.take(); !slices.Equal(ev, []string{"restart demo-web-1", "remove demo-web-1 (parked)"}) {
		t.Errorf("events = %v", ev)
	}
}

// Docker refuses to remove the new container: the next looks at the stack
// report that again without another restart of the old one.
func TestFailedUndoRestartsOnce(t *testing.T) {
	e := newEngine(testImages)
	e.put("old", "demo-web-1", "demo", container.StateRunning, swapVolume)
	e.put("p", swapParked, "demo", container.StateCreated, swapVolume, swapParked, "old+")
	e.keep = "p"
	s := e.service(t)
	for range 3 {
		got, err := s.ResolveInterrupted(t.Context(), "demo")
		if err != nil || len(got) != 1 || got[0].Outcome != "" || !strings.Contains(got[0].Error, "resource busy") {
			t.Fatalf("got %+v, %v", got, err)
		}
	}
	if ev := e.take(); !slices.Equal(ev, []string{"restart demo-web-1"}) {
		t.Errorf("events = %v", ev)
	}
}

// The start failed once; it isn't tried again, and the warning about it
// must not count as settled.
func TestFailedStartIsSkipped(t *testing.T) {
	e := newEngine(testImages)
	e.put("p", "demo-web-1", "demo", container.StateCreated, swapVolume, swapParked, "gone+")
	e.find("p").startError = "port is already allocated"
	got, err := e.service(t).ResolveInterrupted(t.Context(), "demo")
	if err != nil || len(got) != 1 || got[0].Outcome != SwapSkipped || len(e.take()) != 0 {
		t.Errorf("got %+v, %v", got, err)
	}
}
