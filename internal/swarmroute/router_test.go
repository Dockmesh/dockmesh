package swarmroute

import (
	"context"
	"errors"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/clusters"
	"github.com/dockmesh/dockmesh/internal/proxy"
	"github.com/dockmesh/dockmesh/internal/tunnel"
)

type fakeClusters struct {
	members []clusters.Member
	readErr error
	// readerUnproven makes the read host a manager without a proof.
	readerUnproven bool
}

func (f *fakeClusters) Get(_ context.Context, id string) (clusters.Cluster, error) {
	if id != "c1" {
		return clusters.Cluster{}, clusters.ErrNotFound
	}
	reader := clusters.Member{HostID: "h1", NodeID: "nm", Role: clusters.RoleManager, Verified: !f.readerUnproven}
	return clusters.Cluster{ID: id, Members: append([]clusters.Member{reader}, f.members...)}, nil
}

func (f *fakeClusters) ReadHost(context.Context, string) (string, error) {
	if f.readErr != nil {
		return "", f.readErr
	}
	return "h1", nil
}

func (f *fakeClusters) LastNodes(string) ([]agents.SwarmNode, time.Time, bool) {
	return []agents.SwarmNode{{ID: "n1", Hostname: "m1"}, {ID: "n2", Hostname: "w1"}}, time.Time{}, true
}

type fakeSwarm struct {
	mu    sync.Mutex
	svc   agents.SwarmServiceDetail
	tasks []agents.SwarmTask
	reads int
}

func (f *fakeSwarm) SwarmService(_ context.Context, _, service string) (agents.SwarmServiceDetail, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if service != f.svc.Name {
		return agents.SwarmServiceDetail{}, agents.ErrSwarmServiceNotFound
	}
	return f.svc, nil
}

func (f *fakeSwarm) SwarmTasks(_ context.Context, _, service string) (agents.SwarmTasksResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	if service != f.svc.ID {
		return agents.SwarmTasksResp{}, errors.New("wrong service filter " + service)
	}
	return agents.SwarmTasksResp{Tasks: slices.Clone(f.tasks)}, nil
}

func (f *fakeSwarm) set(tasks []agents.SwarmTask) {
	f.mu.Lock()
	f.tasks = tasks
	f.mu.Unlock()
}

type dial struct {
	host string
	t    tunnel.SwarmTarget
}

type fakeAgents struct {
	mu    sync.Mutex
	ready map[string]error
	fail  map[string]error
	dials []dial
}

func (f *fakeAgents) DialSwarm(_ context.Context, host string, t tunnel.SwarmTarget, _ int) (net.Conn, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dials = append(f.dials, dial{host, t})
	if err := f.fail[host]; err != nil {
		return nil, err
	}
	a, b := net.Pipe()
	go func() { _ = b.Close() }()
	return a, nil
}

func (f *fakeAgents) SwarmTunnelReady(host string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ready[host]
}

func (f *fakeAgents) hosts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, d := range f.dials {
		out = append(out, d.host)
	}
	return out
}

type fakeLocal struct{ dials []tunnel.SwarmTarget }

func (f *fakeLocal) Dial(_ context.Context, t tunnel.SwarmTarget, _ int) (net.Conn, error) {
	f.dials = append(f.dials, t)
	a, _ := net.Pipe()
	return a, nil
}

func cid(c byte) string { return strings.Repeat(string(c), 64) }

func task(node string, c byte) agents.SwarmTask {
	return agents.SwarmTask{ID: "t" + string(c), ServiceID: "s1", NodeID: node, DesiredState: "running", State: "running", ContainerID: cid(c)}
}

var target = proxy.SwarmTarget{Cluster: "c1", Service: "app_web", Port: 80}

func newRouter(members []clusters.Member, tasks []agents.SwarmTask) (*Router, *fakeSwarm, *fakeAgents, *fakeClusters) {
	sw := &fakeSwarm{svc: agents.SwarmServiceDetail{SwarmService: agents.SwarmService{ID: "s1", Name: "app_web"}}, tasks: tasks}
	ag := &fakeAgents{ready: map[string]error{}, fail: map[string]error{}}
	cl := &fakeClusters{members: members}
	return New(cl, sw, ag, nil), sw, ag, cl
}

func member(node, host string) clusters.Member {
	return clusters.Member{HostID: host, NodeID: node, Verified: true}
}

// Only running tasks of the service, read from the manager, go into a
// grant; nodes the proxy can't use are listed with the reason.
func TestSnapshotFromManagerTasks(t *testing.T) {
	stopped := task("n1", 'x')
	stopped.State = "shutdown"
	other := task("n1", 'y')
	other.ServiceID = "s2"
	leaving := task("n1", 'z')
	leaving.DesiredState = "shutdown"
	noContainer := task("n1", 'w')
	noContainer.ContainerID = "abc"
	unverified := member("n3", "a3")
	unverified.Verified = false
	r, _, ag, _ := newRouter(
		[]clusters.Member{member("n1", "a1"), member("n2", "a2"), unverified, member("n5", "a5")},
		[]agents.SwarmTask{task("n1", 'a'), task("n1", 'b'), stopped, other, leaving, noContainer,
			task("n2", 'c'), task("n3", 'd'), task("n4", 'e'), task("n5", 'f')},
	)
	ag.ready["a5"] = agents.ErrTunnelNoSwarm
	ag.ready["a2"] = agents.ErrAgentGone
	r.Use([]proxy.SwarmTarget{target})
	c, err := r.DialSwarm(context.Background(), target)
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
	if len(ag.dials) != 1 || ag.dials[0].host != "a1" {
		t.Fatalf("dials = %+v", ag.dials)
	}
	got := ag.dials[0].t
	if got.Cluster != "c1" || got.Node != "n1" || got.Service != "app_web" || !slices.Equal(got.Tasks, []string{cid('a'), cid('b')}) {
		t.Fatalf("grant target = %+v", got)
	}
	st := r.Status(target)
	if len(st.Nodes) != 1 || st.Nodes[0].NodeID != "n1" || st.Nodes[0].Tasks != 2 || st.Nodes[0].Hostname != "m1" {
		t.Fatalf("nodes = %+v", st.Nodes)
	}
	want := map[string]string{"n2": ReasonAgentOff, "n3": ReasonUnverified, "n4": ReasonNoAgent, "n5": ReasonAgentOld}
	if len(st.Skipped) != len(want) {
		t.Fatalf("skipped = %+v", st.Skipped)
	}
	for _, s := range st.Skipped {
		if want[s.NodeID] != s.Reason || s.Tasks != 1 {
			t.Errorf("skipped %+v, want reason %q", s, want[s.NodeID])
		}
	}
}

// Connections go to the node with the fewest open ones; a failed node is
// followed by the next within the same dial.
func TestNodeChoiceAndFailover(t *testing.T) {
	r, _, ag, _ := newRouter([]clusters.Member{member("n1", "a1"), member("n2", "a2")},
		[]agents.SwarmTask{task("n1", 'a'), task("n2", 'b')})
	r.Use([]proxy.SwarmTarget{target})
	first, err := r.DialSwarm(context.Background(), target)
	if err != nil {
		t.Fatal(err)
	}
	second, err := r.DialSwarm(context.Background(), target)
	if err != nil {
		t.Fatal(err)
	}
	if h := ag.hosts(); len(h) != 2 || h[0] == h[1] {
		t.Fatalf("two open connections went to %v", h)
	}
	_ = first.Close()
	_ = first.Close()
	busy := ag.hosts()[1]
	third, err := r.DialSwarm(context.Background(), target)
	if err != nil {
		t.Fatal(err)
	}
	if h := ag.hosts()[2]; h == busy {
		t.Fatalf("third connection went to the busy host %s", h)
	}
	_ = second.Close()
	_ = third.Close()

	ag.fail["a1"] = tunnel.DialRefused{Reason: tunnel.ErrNotOptedIn.Error()}
	for range 4 {
		c, err := r.DialSwarm(context.Background(), target)
		if err != nil {
			t.Fatalf("dial with one node refusing: %v", err)
		}
		_ = c.Close()
	}
	st := r.Status(target)
	for _, n := range st.Nodes {
		if n.Active != 0 {
			t.Errorf("node %s still counts %d open connections", n.NodeID, n.Active)
		}
		if n.NodeID == "n1" && !strings.Contains(n.LastError, "dockmesh.tunnel") {
			t.Errorf("refusal not shown on n1: %+v", n)
		}
	}
	ag.fail["a2"] = tunnel.ErrNoSession
	_, err = r.DialSwarm(context.Background(), target)
	var refused tunnel.DialRefused
	if err == nil || !errors.Is(err, tunnel.ErrNoSession) && !errors.As(err, &refused) {
		t.Fatalf("dial with every node failing: %v", err)
	}
}

// The last task list serves while the manager can't be read, up to
// staleAfter; then connections are refused with the reason.
func TestStaleSnapshot(t *testing.T) {
	r, _, _, cl := newRouter([]clusters.Member{member("n1", "a1")}, []agents.SwarmTask{task("n1", 'a')})
	now := time.Unix(1_800_000_000, 0)
	r.now = func() time.Time { return now }
	r.Use([]proxy.SwarmTarget{target})
	if _, err := r.DialSwarm(context.Background(), target); err != nil {
		t.Fatal(err)
	}
	cl.readErr = clusters.ErrUnreadable
	e := r.entry(keyOf(target), false)
	now = now.Add(30 * time.Second)
	r.read(context.Background(), keyOf(target), e)
	if _, err := r.DialSwarm(context.Background(), target); err != nil {
		t.Fatalf("dial within the stale window: %v", err)
	}
	if st := r.Status(target); !strings.Contains(st.Error, "cluster unreachable") || st.SnapshotAt == nil {
		t.Fatalf("status = %+v", st)
	}
	now = now.Add(31 * time.Second)
	_, err := r.DialSwarm(context.Background(), target)
	var te proxy.TargetError
	if !errors.As(err, &te) || !strings.Contains(te.Reason, "cluster unreachable") {
		t.Fatalf("dial after the stale window: %v", err)
	}
}

func TestNoUsableTask(t *testing.T) {
	for _, tt := range []struct {
		name    string
		members []clusters.Member
		tasks   []agents.SwarmTask
		service string
		want    string
	}{
		{"no running task", []clusters.Member{member("n1", "a1")}, nil, "app_web", "no running task"},
		{"only agent-less nodes", nil, []agents.SwarmTask{task("n1", 'a')}, "app_web", ReasonNoAgent},
		{"service gone", []clusters.Member{member("n1", "a1")}, []agents.SwarmTask{task("n1", 'a')}, "app_gone", "not found"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r, _, ag, _ := newRouter(tt.members, tt.tasks)
			tgt := proxy.SwarmTarget{Cluster: "c1", Service: tt.service, Port: 80}
			_, err := r.DialSwarm(context.Background(), tgt)
			var te proxy.TargetError
			if !errors.As(err, &te) || !strings.Contains(te.Reason, tt.want) {
				t.Fatalf("err = %v, want %q", err, tt.want)
			}
			if len(ag.dials) != 0 {
				t.Fatalf("dialled %+v", ag.dials)
			}
		})
	}
}

// A service whose name matches but whose task list names another service
// ID (a filter resolved by ID prefix) gives no task.
func TestTasksOfAnotherServiceIgnored(t *testing.T) {
	other := task("n1", 'a')
	other.ServiceID = "s1other"
	r, _, ag, _ := newRouter([]clusters.Member{member("n1", "a1")}, []agents.SwarmTask{other})
	if _, err := r.DialSwarm(context.Background(), target); err == nil {
		t.Fatal("dial succeeded")
	}
	if len(ag.dials) != 0 {
		t.Fatalf("dialled %+v", ag.dials)
	}
}

func TestServerNodeDialledLocally(t *testing.T) {
	sw := &fakeSwarm{svc: agents.SwarmServiceDetail{SwarmService: agents.SwarmService{ID: "s1", Name: "app_web"}},
		tasks: []agents.SwarmTask{task("n1", 'a')}}
	ag := &fakeAgents{ready: map[string]error{}, fail: map[string]error{}}
	local := &fakeLocal{}
	r := New(&fakeClusters{members: []clusters.Member{member("n1", "local")}}, sw, ag, local)
	c, err := r.DialSwarm(context.Background(), target)
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
	if len(local.dials) != 1 || local.dials[0].Node != "n1" || len(ag.dials) != 0 {
		t.Fatalf("local %+v agents %+v", local.dials, ag.dials)
	}

	noDocker := New(&fakeClusters{members: []clusters.Member{member("n1", "local")}}, sw, ag, nil)
	_, err = noDocker.DialSwarm(context.Background(), target)
	var te proxy.TargetError
	if !errors.As(err, &te) || !strings.Contains(te.Reason, ReasonLocalDocker) {
		t.Fatalf("err = %v", err)
	}
}

// Use forgets targets of sites that are gone, and Run re-reads the task
// list of the ones in use so moved tasks are followed.
func TestRunFollowsTasks(t *testing.T) {
	r, sw, ag, _ := newRouter([]clusters.Member{member("n1", "a1"), member("n2", "a2")}, []agents.SwarmTask{task("n1", 'a')})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.Run(ctx)
	r.Use([]proxy.SwarmTarget{target})
	waitFor(t, func() bool { return r.Status(target).SnapshotAt != nil })
	sw.set([]agents.SwarmTask{task("n2", 'b')})
	// A failed dial asks for a re-read at once.
	ag.fail["a1"] = errors.New("gone")
	_, _ = r.DialSwarm(ctx, target)
	waitFor(t, func() bool {
		st := r.Status(target)
		return len(st.Nodes) == 1 && st.Nodes[0].NodeID == "n2"
	})
	r.Use(nil)
	if st := r.Status(target); st.SnapshotAt != nil || len(st.Nodes) != 0 {
		t.Fatalf("status of a forgotten target = %+v", st)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Grants name containers only from a task list a proven manager gave.
func TestUnprovenReadHostNotRouted(t *testing.T) {
	r, _, ag, cl := newRouter([]clusters.Member{member("n1", "a1")}, []agents.SwarmTask{task("n1", 'a')})
	cl.readerUnproven = true
	_, err := r.DialSwarm(context.Background(), target)
	var te proxy.TargetError
	if !errors.As(err, &te) || !strings.Contains(te.Reason, "no verified manager") {
		t.Fatalf("err = %v", err)
	}
	if len(ag.dials) != 0 {
		t.Fatalf("dialled %+v", ag.dials)
	}
}

// While the first read keeps failing, connections don't each read the
// cluster again; they get the cached reason until refreshAfterFailure.
func TestFailedFirstReadThrottled(t *testing.T) {
	r, sw, _, cl := newRouter([]clusters.Member{member("n1", "a1")}, []agents.SwarmTask{task("n1", 'a')})
	now := time.Unix(1_800_000_000, 0)
	r.now = func() time.Time { return now }
	cl.readErr = clusters.ErrUnreadable
	reads := 0
	cl2 := &countingClusters{fakeClusters: cl, reads: &reads}
	r.clusters = cl2
	for range 50 {
		if _, err := r.DialSwarm(context.Background(), target); err == nil {
			t.Fatal("dial succeeded without a task list")
		}
	}
	if reads != 1 {
		t.Fatalf("%d cluster reads for 50 connections, want 1", reads)
	}
	now = now.Add(refreshAfterFailure)
	cl.readErr = nil
	if _, err := r.DialSwarm(context.Background(), target); err != nil {
		t.Fatalf("dial after the pause: %v", err)
	}
	if reads != 2 || sw.reads != 1 {
		t.Fatalf("reads %d, task reads %d", reads, sw.reads)
	}
}

type countingClusters struct {
	*fakeClusters
	reads *int
}

func (c *countingClusters) ReadHost(ctx context.Context, id string) (string, error) {
	*c.reads++
	return c.fakeClusters.ReadHost(ctx, id)
}

// Dials that run at the same time see each other: a slow first dial
// already counts on its node, so the next connection picks the other one.
func TestConcurrentDialsSpread(t *testing.T) {
	r, _, ag, _ := newRouter([]clusters.Member{member("n1", "a1"), member("n2", "a2")},
		[]agents.SwarmTask{task("n1", 'a'), task("n2", 'b')})
	slow := &slowAgents{fakeAgents: ag, release: make(chan struct{}), started: make(chan string, 1)}
	r.agents = slow
	errc := make(chan error, 1)
	go func() {
		c, err := r.DialSwarm(context.Background(), target)
		if err == nil {
			_ = c.Close()
		}
		errc <- err
	}()
	first := <-slow.started
	slow.mu.Lock()
	slow.fast = true
	slow.mu.Unlock()
	c, err := r.DialSwarm(context.Background(), target)
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
	close(slow.release)
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
	if h := ag.hosts(); len(h) != 1 || h[0] == first {
		t.Fatalf("second dial went to %v while the first was still dialling %s", h, first)
	}
}

type slowAgents struct {
	*fakeAgents
	mu      sync.Mutex
	fast    bool
	release chan struct{}
	started chan string
}

func (s *slowAgents) DialSwarm(ctx context.Context, host string, t tunnel.SwarmTarget, port int) (net.Conn, error) {
	s.mu.Lock()
	fast := s.fast
	s.mu.Unlock()
	if fast {
		return s.fakeAgents.DialSwarm(ctx, host, t, port)
	}
	s.started <- host
	<-s.release
	a, _ := net.Pipe()
	return a, nil
}
