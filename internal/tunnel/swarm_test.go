package tunnel

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"errors"
	"io"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/api/types/system"
	"github.com/moby/moby/client"
)

type fakeSwarm struct {
	node    SwarmNode
	nodeErr error
	tasks   map[string]ContainerInfo
	calls   atomic.Int32
	seen    []string
}

func (f *fakeSwarm) Node(context.Context) (SwarmNode, error) {
	f.calls.Add(1)
	return f.node, f.nodeErr
}

func (f *fakeSwarm) Tasks() TaskLookup { return f }

func (f *fakeSwarm) Inspect(_ context.Context, id string) (ContainerInfo, error) {
	f.seen = append(f.seen, id)
	c, ok := f.tasks[id]
	if !ok {
		return ContainerInfo{}, errors.New("no such container")
	}
	return c, nil
}

func taskID(c byte) string { return strings.Repeat(string(c), 64) }

func TestAuthorizeSwarm(t *testing.T) {
	key, _ := NewRouteKey()
	now := time.Unix(1_800_000_000, 0)
	gw := Endpoint{IP: netip.MustParseAddr("172.18.0.3"), Bridge: GatewayBridge}
	ok := ContainerInfo{Service: "app_web", OptIn: true, Running: true, ExposedTCP: map[int]bool{80: true}, Endpoints: []Endpoint{gw}}
	with := func(f func(*ContainerInfo)) ContainerInfo {
		c := ok
		c.ExposedTCP = map[int]bool{80: true}
		f(&c)
		return c
	}
	tasks := map[string]ContainerInfo{
		taskID('a'): ok,
		taskID('b'): with(func(c *ContainerInfo) { c.Running = false }),
		taskID('c'): with(func(c *ContainerInfo) { c.Service = "app_other" }),
		taskID('d'): with(func(c *ContainerInfo) { c.OptIn = false }),
		taskID('e'): with(func(c *ContainerInfo) { c.Endpoints = nil }),
		taskID('f'): with(func(c *ContainerInfo) { c.ExposedTCP = map[int]bool{}; c.LabelTCP = map[int]bool{8080: true} }),
	}
	worker := SwarmNode{Active: true, NodeID: "node1"}
	manager := SwarmNode{Active: true, NodeID: "node1", Cluster: "cluster1"}
	grant := func(port int, ids ...string) Route {
		return Route{Agent: "a1", Kind: RouteSwarmTask, Cluster: "cluster1", Node: "node1", Service: "app_web", Tasks: ids, Port: port}
	}
	tests := []struct {
		name    string
		node    SwarmNode
		r       Route
		noSwarm bool
		wantErr error
	}{
		{name: "task on a worker", node: worker, r: grant(80, taskID('a'))},
		{name: "task on a manager", node: manager, r: grant(80, taskID('a'))},
		{name: "stopped task is skipped", node: worker, r: grant(80, taskID('b'), taskID('a'))},
		{name: "port from the ports label", node: worker, r: grant(8080, taskID('f'))},
		{name: "other node", node: SwarmNode{Active: true, NodeID: "node2"}, r: grant(80, taskID('a')), wantErr: ErrNoSwarm},
		{name: "other cluster", node: SwarmNode{Active: true, NodeID: "node1", Cluster: "cluster2"}, r: grant(80, taskID('a')), wantErr: ErrNoSwarm},
		{name: "node left the swarm", node: SwarmNode{NodeID: "node1"}, r: grant(80, taskID('a')), wantErr: ErrNoSwarm},
		{name: "container of another service", node: worker, r: grant(80, taskID('c')), wantErr: ErrNotService},
		{name: "task without opt-in", node: worker, r: grant(80, taskID('d')), wantErr: ErrNotOptedIn},
		{name: "task only on internal networks", node: worker, r: grant(80, taskID('e')), wantErr: ErrNoContainerIP},
		{name: "port not allowed", node: worker, r: grant(22, taskID('a')), wantErr: ErrPortNotExposed},
		{name: "task gone", node: worker, r: grant(80, taskID('9')), wantErr: errors.New("inspect")},
		{name: "no swarm resolver", node: worker, r: grant(80, taskID('a')), noSwarm: true, wantErr: ErrNoResolver},
		{name: "short container ID", node: worker, r: grant(80, "aaaaaaaaaaaa"), wantErr: ErrBadSwarmTask},
		{name: "container name", node: worker, r: grant(80, "app_web.1.x"), wantErr: ErrBadSwarmTask},
		{name: "no tasks", node: worker, r: grant(80), wantErr: ErrBadSwarmTask},
		{name: "too many tasks", node: worker, r: grant(80, slices.Repeat([]string{taskID('a')}, MaxGrantTasks+1)...), wantErr: ErrBadSwarmTask},
		{name: "also names a container", node: worker, r: func() Route { r := grant(80, taskID('a')); r.Container = "web"; return r }(), wantErr: ErrBadSwarmTask},
		{name: "no node", node: worker, r: func() Route { r := grant(80, taskID('a')); r.Node = ""; return r }(), wantErr: ErrBadSwarmTask},
		{name: "bad service", node: worker, r: func() Route { r := grant(80, taskID('a')); r.Service = "../x"; return r }(), wantErr: ErrBadSwarmTask},
		{name: "unknown kind", node: worker, r: func() Route { r := grant(80, taskID('a')); r.Kind = "host"; return r }(), wantErr: ErrRouteKind},
		{name: "container route with task fields", node: worker, r: Route{Agent: "a1", Container: "web", Tasks: []string{taskID('a')}, Port: 80}, wantErr: ErrBadContainerRef},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sw := &fakeSwarm{node: tt.node, tasks: tasks}
			a := &Authorizer{
				ServerKey: key.Public().(ed25519.PublicKey), Self: "a1", Resolver: fakeResolver{}, Swarm: sw,
				Now:        func() time.Time { return now },
				localAddrs: func() (map[netip.Addr]bool, error) { return map[netip.Addr]bool{}, nil },
			}
			if tt.noSwarm {
				a.Swarm = nil
			}
			got, err := a.Authorize(context.Background(), signAt(t, key, tt.r, now))
			if tt.wantErr != nil {
				if err == nil || (!errors.Is(err, tt.wantErr) && !strings.Contains(err.Error(), tt.wantErr.Error())) {
					t.Fatalf("err = %v, want %v", err, tt.wantErr)
				}
				return
			}
			want := "172.18.0.3:" + strconv.Itoa(tt.r.Port)
			if err != nil || got.Addr != want || got.Bridge != GatewayBridge {
				t.Fatalf("got %v, %v; want %s on %s", got, err, want, GatewayBridge)
			}
			for _, id := range sw.seen {
				if !slices.Contains(tt.r.Tasks, id) {
					t.Errorf("inspected %s, which the grant does not name", id)
				}
			}
		})
	}
}

func TestAuthorizeSwarmSpreadsTasks(t *testing.T) {
	key, _ := NewRouteKey()
	now := time.Unix(1_800_000_000, 0)
	info := func(ip string) ContainerInfo {
		return ContainerInfo{Service: "web", OptIn: true, Running: true, ExposedTCP: map[int]bool{80: true},
			Endpoints: []Endpoint{{IP: netip.MustParseAddr(ip), Bridge: GatewayBridge}}}
	}
	sw := &fakeSwarm{node: SwarmNode{Active: true, NodeID: "n1"}, tasks: map[string]ContainerInfo{taskID('a'): info("172.18.0.3"), taskID('b'): info("172.18.0.4")}}
	a := &Authorizer{ServerKey: key.Public().(ed25519.PublicKey), Self: "a1", Swarm: sw, Now: func() time.Time { return now },
		localAddrs: func() (map[netip.Addr]bool, error) { return map[netip.Addr]bool{}, nil }}
	got := map[string]int{}
	for range 10 {
		r := Route{Agent: "a1", Kind: RouteSwarmTask, Cluster: "c1", Node: "n1", Service: "web", Tasks: []string{taskID('a'), taskID('b')}, Port: 80}
		tg, err := a.Authorize(context.Background(), signAt(t, key, r, now))
		if err != nil {
			t.Fatal(err)
		}
		got[tg.Addr]++
	}
	if got["172.18.0.3:80"] != 5 || got["172.18.0.4:80"] != 5 {
		t.Fatalf("dials = %v, want 5 each", got)
	}
	if n := sw.calls.Load(); n != 1 {
		t.Fatalf("Node read %d times within its TTL, want 1", n)
	}
	now = now.Add(swarmNodeTTL)
	r := Route{Agent: "a1", Kind: RouteSwarmTask, Cluster: "c1", Node: "n1", Service: "web", Tasks: []string{taskID('a')}, Port: 80}
	if _, err := a.Authorize(context.Background(), signAt(t, key, r, now)); err != nil {
		t.Fatal(err)
	}
	if n := sw.calls.Load(); n != 2 {
		t.Fatalf("Node read %d times after its TTL, want 2", n)
	}
}

func TestAuthorizeSwarmBoundsWork(t *testing.T) {
	key, _ := NewRouteKey()
	now := time.Unix(1_800_000_000, 0)
	ids := make([]string, MaxGrantTasks)
	tasks := map[string]ContainerInfo{}
	for i := range ids {
		ids[i] = strings.Repeat(strconv.FormatInt(int64(i%16), 16), 63) + strconv.FormatInt(int64(i/16), 16)
	}
	stopped := ContainerInfo{Service: "web", OptIn: true, ExposedTCP: map[int]bool{80: true}}
	unlabelled := ContainerInfo{Service: "web", Running: true, ExposedTCP: map[int]bool{80: true}}
	other := ContainerInfo{Service: "db", OptIn: true, Running: true, ExposedTCP: map[int]bool{80: true}}
	tests := []struct {
		name      string
		info      ContainerInfo
		wantErr   error
		wantTries int
	}{
		{name: "stopped tasks: at most maxTaskTries", info: stopped, wantErr: ErrNotRunning, wantTries: maxTaskTries},
		{name: "tasks without opt-in: at most maxTaskTries", info: unlabelled, wantErr: ErrNotOptedIn, wantTries: maxTaskTries},
		{name: "container of another service ends the search", info: other, wantErr: ErrNotService, wantTries: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, id := range ids {
				tasks[id] = tt.info
			}
			sw := &fakeSwarm{node: SwarmNode{Active: true, NodeID: "n1"}, tasks: tasks}
			a := &Authorizer{ServerKey: key.Public().(ed25519.PublicKey), Self: "a1", Swarm: sw, Now: func() time.Time { return now },
				localAddrs: func() (map[netip.Addr]bool, error) { return map[netip.Addr]bool{}, nil }}
			r := Route{Agent: "a1", Kind: RouteSwarmTask, Cluster: "c1", Node: "n1", Service: "web", Tasks: ids, Port: 80}
			if _, err := a.Authorize(context.Background(), signAt(t, key, r, now)); !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
			if len(sw.seen) != tt.wantTries {
				t.Fatalf("inspected %d tasks, want %d", len(sw.seen), tt.wantTries)
			}
		})
	}
}

func TestSwarmNodeErrorIsReused(t *testing.T) {
	key, _ := NewRouteKey()
	now := time.Unix(1_800_000_000, 0)
	sw := &fakeSwarm{nodeErr: errors.New("daemon busy")}
	a := &Authorizer{ServerKey: key.Public().(ed25519.PublicKey), Self: "a1", Swarm: sw, Now: func() time.Time { return now }}
	r := Route{Agent: "a1", Kind: RouteSwarmTask, Cluster: "c1", Node: "n1", Service: "web", Tasks: []string{taskID('a')}, Port: 80}
	for range 3 {
		if _, err := a.Authorize(context.Background(), signAt(t, key, r, now)); err == nil || !strings.Contains(err.Error(), "daemon busy") {
			t.Fatalf("err = %v", err)
		}
	}
	if n := sw.calls.Load(); n != 1 {
		t.Fatalf("Node read %d times, want 1", n)
	}
	now = now.Add(swarmNodeErrorTTL)
	_, _ = a.Authorize(context.Background(), signAt(t, key, r, now))
	if n := sw.calls.Load(); n != 2 {
		t.Fatalf("Node read %d times after the error TTL, want 2", n)
	}
}

func TestTaskLookupReadsSharedStateOnce(t *testing.T) {
	gw := netOf("ed198bfb35847b8d54fb", GatewayBridge, "bridge", "172.18.0.0/16")
	gw.Options = map[string]string{"com.docker.network.bridge.name": GatewayBridge}
	gw.Containers = map[string]network.EndpointResource{}
	f := &countingDocker{swarmDocker: swarmDocker{fakeDocker: fakeDocker{nets: map[string]network.Inspect{GatewayBridge: gw}}}}
	for i := range 3 {
		id := taskID(byte('a' + i))
		gw.Containers[id] = network.EndpointResource{IPv4Address: netip.MustParsePrefix("172.18.0." + strconv.Itoa(3+i) + "/16")}
	}
	lookup := DockerResolver{Client: f, bridgesNIC: func(string) bool { return false }}.Tasks()
	for i := range 3 {
		id := taskID(byte('a' + i))
		f.c = container.InspectResponse{ID: id, Image: "img", State: &container.State{Running: true}, HostConfig: &container.HostConfig{},
			Config: &container.Config{Labels: map[string]string{TargetLabel: "true", ServiceLabel: "web"}}}
		info, err := lookup.Inspect(context.Background(), id)
		if err != nil || len(info.Endpoints) != 1 {
			t.Fatalf("task %d: %+v, %v", i, info, err)
		}
	}
	if f.nets != 1 || f.images != 1 {
		t.Fatalf("network inspects = %d, image inspects = %d; want 1 each", f.nets, f.images)
	}
}

type countingDocker struct {
	swarmDocker
	nets, images int
}

func (f *countingDocker) ContainerInspect(ctx context.Context, id string, o client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	return f.swarmDocker.ContainerInspect(ctx, id, o)
}

func (f *countingDocker) NetworkInspect(ctx context.Context, id string, o client.NetworkInspectOptions) (client.NetworkInspectResult, error) {
	f.nets++
	return f.swarmDocker.NetworkInspect(ctx, id, o)
}

func (f *countingDocker) ImageInspect(ctx context.Context, image string, o ...client.ImageInspectOption) (client.ImageInspectResult, error) {
	f.images++
	return f.swarmDocker.ImageInspect(ctx, image, o...)
}

func TestSwarmGrantFitsRequest(t *testing.T) {
	key, _ := NewRouteKey()
	ids := make([]string, MaxGrantTasks)
	for i := range ids {
		ids[i] = strings.Repeat("f", 64)
	}
	r := Route{Agent: strings.Repeat("a", 36), Kind: RouteSwarmTask, Cluster: strings.Repeat("c", 25), Node: strings.Repeat("n", 25),
		Service: strings.Repeat("s", 128), Tasks: ids, Port: 65535}
	tok := signAt(t, key, r, time.Now())
	if err := writeRequest(io.Discard, tok); err != nil {
		t.Fatalf("grant with %d tasks: %v (%d bytes)", MaxGrantTasks, err, len(tok))
	}
}

func TestDialSwarmThroughTunnel(t *testing.T) {
	target := echoTarget(t)
	sw := &fakeSwarm{node: SwarmNode{Active: true, NodeID: "n1"}, tasks: map[string]ContainerInfo{
		taskID('a'): {Service: "app_web", OptIn: true, Running: true, ExposedTCP: map[int]bool{target.Port: true},
			Endpoints: []Endpoint{{IP: netip.MustParseAddr("127.0.0.1"), Bridge: GatewayBridge}}},
	}}
	h := startAuthHarness(t, &Authorizer{Resolver: fakeResolver{}, Swarm: sw, allowLoopback: true})
	st := SwarmTarget{Cluster: "c1", Node: "n1", Service: "app_web", Tasks: []string{taskID('a')}}

	c, err := h.srv.DialSwarm(context.Background(), "a1", st, target.Port)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := io.WriteString(c, "hello\n"); err != nil {
		t.Fatal(err)
	}
	if line, err := bufio.NewReader(c).ReadString('\n'); err != nil || line != "hello\n" {
		t.Fatalf("echo = %q, %v", line, err)
	}

	other := st
	other.Node = "n2"
	_, err = h.srv.DialSwarm(context.Background(), "a1", other, target.Port)
	var refused DialRefused
	if !errors.As(err, &refused) || refused.Reason != ErrNoSwarm.Error() {
		t.Fatalf("other node: err = %v", err)
	}
	if _, err := h.srv.DialSwarm(context.Background(), "a1", SwarmTarget{Cluster: "c1", Node: "n1", Service: "app_web"}, target.Port); !errors.Is(err, ErrBadSwarmTask) {
		t.Fatalf("no tasks: err = %v", err)
	}
}

// swarmDocker adds the Swarm calls to fakeDocker.
type swarmDocker struct {
	fakeDocker
	info system.Info
}

func (f swarmDocker) Info(context.Context, client.InfoOptions) (client.SystemInfoResult, error) {
	return client.SystemInfoResult{Info: f.info}, nil
}

func TestDockerResolverInspectTask(t *testing.T) {
	id := taskID('a')
	gwbridge := func(name string, opts map[string]string, eps map[string]network.EndpointResource) network.Inspect {
		n := netOf("ed198bfb35847b8d54fb", name, "bridge", "172.18.0.0/16")
		n.Options = opts
		n.Containers = eps
		return n
	}
	gwOpts := map[string]string{"com.docker.network.bridge.name": GatewayBridge}
	ep := map[string]network.EndpointResource{
		id:             {Name: "gateway_bf992f30ccbb", IPv4Address: netip.MustParsePrefix("172.18.0.3/16")},
		"ingress-sbox": {Name: "gateway_ingress-sbox", IPv4Address: netip.MustParsePrefix("172.18.0.2/16")},
	}
	task := func(cid string, labels map[string]string) container.InspectResponse {
		return container.InspectResponse{
			ID:              cid,
			Image:           "img",
			State:           &container.State{Running: true},
			HostConfig:      &container.HostConfig{},
			Config:          &container.Config{Labels: labels, ExposedPorts: network.PortSet{network.MustParsePort("80/tcp"): {}}},
			NetworkSettings: &container.NetworkSettings{Networks: map[string]*network.EndpointSettings{"app_net": {NetworkID: "overlay00000000a", IPAddress: netip.MustParseAddr("10.0.1.4")}}},
		}
	}
	labels := map[string]string{TargetLabel: "true", ServiceLabel: "app_web", PortsLabel: "8080"}
	tests := []struct {
		name    string
		c       container.InspectResponse
		gw      network.Inspect
		want    []Endpoint
		wantErr bool
	}{
		{name: "gwbridge address", c: task(id, labels), gw: gwbridge(GatewayBridge, gwOpts, ep),
			want: []Endpoint{{IP: netip.MustParseAddr("172.18.0.3"), Bridge: GatewayBridge}}},
		{name: "task without gwbridge endpoint", c: task(id, labels), gw: gwbridge(GatewayBridge, gwOpts, map[string]network.EndpointResource{})},
		{name: "address outside the gwbridge subnet", c: task(id, labels), gw: gwbridge(GatewayBridge, gwOpts,
			map[string]network.EndpointResource{id: {IPv4Address: netip.MustParsePrefix("192.168.1.9/24")}})},
		{name: "gwbridge that names a LAN bridge", c: task(id, labels), gw: gwbridge(GatewayBridge, map[string]string{"com.docker.network.bridge.name": "vmbr0"}, ep)},
		{name: "gwbridge is not a bridge", c: task(id, labels), gw: func() network.Inspect {
			n := gwbridge(GatewayBridge, gwOpts, ep)
			n.Driver = "macvlan"
			return n
		}()},
		{name: "inspect answers another container", c: task(taskID('b'), labels), gw: gwbridge(GatewayBridge, gwOpts, ep), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := DockerResolver{
				Client:     swarmDocker{fakeDocker: fakeDocker{c: tt.c, nets: map[string]network.Inspect{GatewayBridge: tt.gw}}},
				bridgesNIC: func(br string) bool { return br == "vmbr0" },
			}
			info, err := d.Tasks().Inspect(context.Background(), id)
			if tt.wantErr {
				if err == nil {
					t.Fatal("want an error")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if info.Service != "app_web" || !info.OptIn || !info.Running || !info.ExposedTCP[80] || !info.LabelTCP[8080] {
				t.Errorf("info = %+v", info)
			}
			if len(info.Endpoints) != len(tt.want) {
				t.Fatalf("endpoints = %v, want %v", info.Endpoints, tt.want)
			}
			for i := range tt.want {
				if info.Endpoints[i] != tt.want[i] {
					t.Errorf("endpoint %d = %v, want %v", i, info.Endpoints[i], tt.want[i])
				}
			}
		})
	}
}

func TestDockerResolverNode(t *testing.T) {
	tests := []struct {
		name string
		info swarm.Info
		want SwarmNode
	}{
		{name: "manager", info: swarm.Info{NodeID: "n1", LocalNodeState: swarm.LocalNodeStateActive, ControlAvailable: true,
			Cluster: &swarm.ClusterInfo{ID: "c1"}}, want: SwarmNode{Active: true, NodeID: "n1", Cluster: "c1"}},
		{name: "worker", info: swarm.Info{NodeID: "n2", LocalNodeState: swarm.LocalNodeStateActive}, want: SwarmNode{Active: true, NodeID: "n2"}},
		{name: "not in a swarm", info: swarm.Info{LocalNodeState: swarm.LocalNodeStateInactive}, want: SwarmNode{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := DockerResolver{Client: swarmDocker{info: system.Info{Swarm: tt.info}}}.Node(context.Background())
			if err != nil || got != tt.want {
				t.Fatalf("got %+v, %v; want %+v", got, err, tt.want)
			}
		})
	}
}

func TestParsePorts(t *testing.T) {
	tests := []struct {
		in   string
		want []int
	}{
		{in: "8080", want: []int{8080}},
		{in: "8080, 9000", want: []int{8080, 9000}},
		{in: "", want: nil},
		{in: "8080,", want: nil},
		{in: "8080,ssh", want: nil},
		{in: "0", want: nil},
		{in: "65536", want: nil},
		{in: "8000-8010", want: nil},
		{in: "+8080", want: nil},
		{in: strings.TrimSuffix(strings.Repeat("1,", maxLabelPorts+1), ","), want: nil},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got := parsePorts(tt.in)
			if len(got) != len(tt.want) {
				t.Fatalf("parsePorts(%q) = %v, want %v", tt.in, got, tt.want)
			}
			for _, p := range tt.want {
				if !got[p] {
					t.Errorf("port %d missing", p)
				}
			}
		})
	}
}

type cancelAwareSwarm struct{ fakeSwarm }

func (f *cancelAwareSwarm) Node(ctx context.Context) (SwarmNode, error) {
	f.calls.Add(1)
	if err := ctx.Err(); err != nil {
		return SwarmNode{}, err
	}
	return f.node, nil
}

func TestSwarmNodeIgnoresCallerCancel(t *testing.T) {
	key, _ := NewRouteKey()
	now := time.Unix(1_800_000_000, 0)
	sw := &cancelAwareSwarm{fakeSwarm{node: SwarmNode{Active: true, NodeID: "n1"}, tasks: map[string]ContainerInfo{
		taskID('a'): {Service: "web", OptIn: true, Running: true, ExposedTCP: map[int]bool{80: true},
			Endpoints: []Endpoint{{IP: netip.MustParseAddr("172.18.0.3"), Bridge: GatewayBridge}}}}}}
	a := &Authorizer{ServerKey: key.Public().(ed25519.PublicKey), Self: "a1", Swarm: sw, Now: func() time.Time { return now },
		localAddrs: func() (map[netip.Addr]bool, error) { return map[netip.Addr]bool{}, nil }}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := Route{Agent: "a1", Kind: RouteSwarmTask, Cluster: "c1", Node: "n1", Service: "web", Tasks: []string{taskID('a')}, Port: 80}
	_, _ = a.Authorize(ctx, signAt(t, key, r, now))
	if _, err := a.Authorize(context.Background(), signAt(t, key, r, now)); err != nil {
		t.Fatalf("dial after a cancelled one: %v", err)
	}
}
