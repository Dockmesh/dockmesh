package tunnel

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"sync"
	"sync/atomic"
	"time"

	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"
)

// SwarmResolver looks up the agent's own Swarm node and its task
// containers.
type SwarmResolver interface {
	Node(ctx context.Context) (SwarmNode, error)
	// Tasks returns a lookup for the tasks of one grant, which reads what
	// the tasks share (docker_gwbridge, their image) only once.
	Tasks() TaskLookup
}

// TaskLookup resolves a task container by its full ID. Endpoints hold only
// its docker_gwbridge address: a task's own networks are overlays, which
// are not routed from the host's network namespace.
type TaskLookup interface {
	Inspect(ctx context.Context, id string) (ContainerInfo, error)
}

// SwarmNode is the daemon's view of its Swarm membership. Cluster is only
// known on managers.
type SwarmNode struct {
	Active  bool
	NodeID  string
	Cluster string
}

// GatewayBridge is the bridge network that gives Swarm task containers
// their way to the host; the dial is bound to its interface.
const GatewayBridge = "docker_gwbridge"

// ServiceLabel is the label Docker sets on every task container.
const ServiceLabel = "com.docker.swarm.service.name"

var (
	ErrRouteKind    = errors.New("unknown route kind")
	ErrBadSwarmTask = errors.New("invalid Swarm task route")
	ErrNoSwarm      = errors.New("this host is not the Swarm node the route names")
	ErrNotService   = errors.New("container is not a task of the service")
)

var (
	containerID = regexp.MustCompile(`^[0-9a-f]{64}$`)
	swarmID     = regexp.MustCompile(`^[a-z0-9]{1,64}$`)
)

// swarmNodeTTL is how long the daemon's Swarm state is reused between
// dials; a node that left the Swarm keeps no task containers, so a stale
// answer can't make one reachable.
const swarmNodeTTL = 10 * time.Second

// A daemon that doesn't answer `info` (a manager without quorum) must not
// hold every Swarm dial: the call is bounded, and its failure is reused
// for a while like an answer.
const (
	swarmNodeTimeout  = 3 * time.Second
	swarmNodeErrorTTL = 2 * time.Second
)

// maxTaskTries bounds the tasks one dial inspects; the server tries the
// next node when all of them fail.
const maxTaskTries = 8

type swarmState struct {
	mu   sync.Mutex
	node SwarmNode
	err  error
	at   time.Time
	rr   atomic.Uint64
}

func (a *Authorizer) swarmNode(ctx context.Context, now time.Time) (SwarmNode, error) {
	a.swarm.mu.Lock()
	defer a.swarm.mu.Unlock()
	ttl := swarmNodeTTL
	if a.swarm.err != nil {
		ttl = swarmNodeErrorTTL
	}
	if !a.swarm.at.IsZero() && now.Sub(a.swarm.at) < ttl && !now.Before(a.swarm.at) {
		return a.swarm.node, a.swarm.err
	}
	// The answer is shared by every dial, so one caller giving up must not
	// become the cached error.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), swarmNodeTimeout)
	defer cancel()
	n, err := a.Swarm.Node(ctx)
	if err != nil {
		err = fmt.Errorf("read swarm state: %w", err)
	}
	a.swarm.node, a.swarm.err, a.swarm.at = n, err, now
	return n, err
}

// authorizeSwarm allows a dial to one of the grant's task containers: on
// this node of the grant's Swarm, a task of the named service, running,
// opted in, on an allowed port, at its docker_gwbridge address. The
// container list comes from the manager through the server, so a
// standalone container that copies the service label is never a target.
// Tasks are tried round-robin, at most maxTaskTries; the first that passes
// is dialled. A container of another service or on the host network means
// the grant itself is wrong, so it ends the search; other refusals may
// differ between old and new tasks during a rolling update.
func (a *Authorizer) authorizeSwarm(ctx context.Context, r Route, now time.Time) (Target, error) {
	if r.Container != "" || !swarmID.MatchString(r.Cluster) || !swarmID.MatchString(r.Node) ||
		!containerRef.MatchString(r.Service) || len(r.Tasks) == 0 || len(r.Tasks) > MaxGrantTasks {
		return Target{}, ErrBadSwarmTask
	}
	for _, id := range r.Tasks {
		if !containerID.MatchString(id) {
			return Target{}, ErrBadSwarmTask
		}
	}
	if r.Port < 1 || r.Port > 65535 {
		return Target{}, ErrPortNotExposed
	}
	if a.Swarm == nil {
		return Target{}, ErrNoResolver
	}
	node, err := a.swarmNode(ctx, now)
	if err != nil {
		return Target{}, err
	}
	if !node.Active || node.NodeID != r.Node || (node.Cluster != "" && node.Cluster != r.Cluster) {
		return Target{}, ErrNoSwarm
	}
	addrs, err := a.hostAddrs()
	if err != nil {
		return Target{}, err
	}
	lookup := a.Swarm.Tasks()
	n := len(r.Tasks)
	start := int(a.swarm.rr.Add(1) % uint64(n)) //nolint:gosec // n is 1..MaxGrantTasks
	var first error
	for i := range min(n, maxTaskTries) {
		id := r.Tasks[(start+i)%n]
		t, err := task(ctx, lookup, id, r.Service, r.Port, addrs, a.allowLoopback)
		if err == nil {
			return t, nil
		}
		if first == nil {
			first = err
		}
		if errors.Is(err, ErrNotService) || errors.Is(err, ErrHostNetwork) {
			return Target{}, err
		}
	}
	return Target{}, first
}

func task(ctx context.Context, lookup TaskLookup, id, service string, port int, addrs map[netip.Addr]bool, loopback bool) (Target, error) {
	info, err := lookup.Inspect(ctx, id)
	if err != nil {
		return Target{}, fmt.Errorf("inspect %s: %w", id[:12], err)
	}
	if info.Service != service {
		return Target{}, ErrNotService
	}
	return pickTarget(info, port, addrs, loopback)
}

func (d DockerResolver) Node(ctx context.Context) (SwarmNode, error) {
	res, err := d.Client.Info(ctx, client.InfoOptions{})
	if err != nil {
		return SwarmNode{}, err
	}
	sw := res.Info.Swarm
	n := SwarmNode{Active: sw.LocalNodeState == swarm.LocalNodeStateActive, NodeID: sw.NodeID}
	if sw.Cluster != nil {
		n.Cluster = sw.Cluster.ID
	}
	return n, nil
}

func (d DockerResolver) Tasks() TaskLookup {
	return &taskLookup{d: d, images: map[string]map[string]string{}}
}

// taskLookup serves one grant, so it is used by one goroutine only.
type taskLookup struct {
	d        DockerResolver
	gw       network.Inspect
	gwLoaded bool
	images   map[string]map[string]string
}

func (l *taskLookup) Inspect(ctx context.Context, id string) (ContainerInfo, error) {
	d := l.d
	res, err := d.Client.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		return ContainerInfo{}, err
	}
	c := res.Container
	if c.ID != id {
		return ContainerInfo{}, errors.New("container ID mismatch")
	}
	info := ContainerInfo{ExposedTCP: map[int]bool{}, LabelTCP: map[int]bool{}}
	if c.State != nil {
		info.Running = c.State.Running
	}
	if c.HostConfig != nil {
		info.NetworkMode = string(c.HostConfig.NetworkMode)
		for p := range c.HostConfig.PortBindings {
			addPort(info.ExposedTCP, p)
		}
	}
	if c.Config != nil {
		for p := range c.Config.ExposedPorts {
			addPort(info.ExposedTCP, p)
		}
		info.Service = c.Config.Labels[ServiceLabel]
		img, seen := l.images[c.Image]
		if !seen {
			img = d.imageLabels(ctx, c.Image)
			l.images[c.Image] = img
		}
		consent(&info, img, c.Config.Labels)
	}
	if !info.OptIn || !info.Running {
		return info, nil
	}
	if ep, ok := l.gatewayEndpoint(ctx, id); ok {
		info.Endpoints = append(info.Endpoints, ep)
	}
	return info, nil
}

// gatewayEndpoint finds the container's address on docker_gwbridge, whose
// Containers map is keyed by the full container ID.
func (l *taskLookup) gatewayEndpoint(ctx context.Context, id string) (Endpoint, bool) {
	if !l.gwLoaded {
		l.gwLoaded = true
		n, err := l.d.Client.NetworkInspect(ctx, GatewayBridge, client.NetworkInspectOptions{})
		if err != nil {
			return Endpoint{}, false
		}
		l.gw = n.Network
	}
	if l.gw.Name != GatewayBridge {
		return Endpoint{}, false
	}
	ep, ok := l.gw.Containers[id]
	if !ok || !ep.IPv4Address.IsValid() {
		return Endpoint{}, false
	}
	ip := ep.IPv4Address.Addr()
	br := l.d.bridgeOfNet(l.gw, ip)
	if br == "" {
		return Endpoint{}, false
	}
	return Endpoint{IP: ip, Bridge: br}, true
}
