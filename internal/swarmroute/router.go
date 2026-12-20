// Package swarmroute carries proxy connections to Swarm services: it keeps
// the running tasks of every service a site points at and opens each
// connection through the agent tunnel of a node that runs one of them.
package swarmroute

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"regexp"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/clusters"
	"github.com/dockmesh/dockmesh/internal/proxy"
	"github.com/dockmesh/dockmesh/internal/tunnel"
)

// Clusters is what the router needs from the cluster service.
type Clusters interface {
	Get(ctx context.Context, id string) (clusters.Cluster, error)
	ReadHost(ctx context.Context, id string) (string, error)
	LastNodes(id string) ([]agents.SwarmNode, time.Time, bool)
}

// Swarm reads a cluster's services and tasks through a manager host.
type Swarm interface {
	SwarmService(ctx context.Context, hostID, service string) (agents.SwarmServiceDetail, error)
	SwarmTasks(ctx context.Context, hostID, service string) (agents.SwarmTasksResp, error)
}

// Agents dials task containers through an agent's tunnel.
type Agents interface {
	DialSwarm(ctx context.Context, hostID string, t tunnel.SwarmTarget, port int) (net.Conn, error)
	SwarmTunnelReady(hostID string) error
}

// LocalDialer dials task containers on the server's own node.
type LocalDialer interface {
	Dial(ctx context.Context, t tunnel.SwarmTarget, port int) (net.Conn, error)
}

const (
	// pollEvery is how often the task list of a target in use is read.
	pollEvery = 5 * time.Second
	// staleAfter is how long the last task list is used while the cluster
	// can't be read (a manager failover); then connections are refused.
	staleAfter = 60 * time.Second
	// refreshAfterFailure debounces the re-read a failed dial asks for.
	refreshAfterFailure = time.Second
	readTimeout         = 10 * time.Second
	// localHost is the host ID of the server's own Docker.
	localHost = "local"
)

// Reasons a node with running tasks is not routed to.
const (
	ReasonNoAgent     = "no Dockmesh agent on this node"
	ReasonUnverified  = "the node's identity is not verified"
	ReasonAgentOld    = "the agent is too old for Swarm routes"
	ReasonAgentOff    = "the agent is offline"
	ReasonLocalDocker = "the server's Docker is not reachable"
)

var containerID = regexp.MustCompile(`^[0-9a-f]{64}$`)

type key struct{ cluster, service string }

func keyOf(t proxy.SwarmTarget) key { return key{t.Cluster, t.Service} }

// node is a node the router can send connections to.
type node struct {
	id, host, hostname string
	tasks              []string
}

type snapshot struct {
	readAt  time.Time
	err     error
	nodes   []node
	skipped []proxy.SwarmSkippedNode
}

type entry struct {
	// reading serializes reads of the entry's task list.
	reading sync.Mutex
	snap    snapshot
	// nodeErr is the last dial failure per node ID.
	nodeErr      map[string]string
	refreshAfter time.Time
	// triedAt is the last read, failed or not.
	triedAt time.Time
}

// Router implements proxy.SwarmDialer.
type Router struct {
	clusters Clusters
	swarm    Swarm
	agents   Agents
	local    LocalDialer
	now      func() time.Time

	mu      sync.Mutex
	entries map[key]*entry
	// active counts the open connections per host across all targets.
	active map[string]int64
	rr     atomic.Uint64
	kick   chan key
}

// New makes a router. local may be nil when the server has no Docker.
func New(c Clusters, s Swarm, a Agents, local LocalDialer) *Router {
	return &Router{clusters: c, swarm: s, agents: a, local: local, now: time.Now,
		entries: map[key]*entry{}, active: map[string]int64{}, kick: make(chan key, 64)}
}

// Run re-reads the task lists of the targets in use until ctx ends.
func (r *Router) Run(ctx context.Context) {
	t := time.NewTicker(pollEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case k := <-r.kick:
			r.refreshAsync(ctx, k)
		case <-t.C:
			r.mu.Lock()
			keys := make([]key, 0, len(r.entries))
			for k := range r.entries {
				keys = append(keys, k)
			}
			r.mu.Unlock()
			for _, k := range keys {
				r.refreshAsync(ctx, k)
			}
		}
	}
}

// refreshAsync reads k's task list unless a read of it is running.
func (r *Router) refreshAsync(ctx context.Context, k key) {
	e := r.entry(k, false)
	if e == nil || !e.reading.TryLock() {
		return
	}
	go func() {
		defer e.reading.Unlock()
		r.read(ctx, k, e)
	}()
}

// Use keeps the targets of enabled sites and forgets the rest.
func (r *Router) Use(targets []proxy.SwarmTarget) {
	keep := map[key]bool{}
	for _, t := range targets {
		keep[keyOf(t)] = true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for k := range r.entries {
		if !keep[k] {
			delete(r.entries, k)
		}
	}
	for k := range keep {
		if r.entries[k] == nil {
			r.entries[k] = &entry{nodeErr: map[string]string{}}
			select {
			case r.kick <- k:
			default:
			}
		}
	}
}

func (r *Router) entry(k key, create bool) *entry {
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.entries[k]
	if e == nil && create {
		e = &entry{nodeErr: map[string]string{}}
		r.entries[k] = e
	}
	return e
}

// read builds a fresh snapshot of k. A failed read keeps the nodes of the
// last good one, which current stops using once it is staleAfter old.
func (r *Router) read(ctx context.Context, k key, e *entry) {
	ctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	nodes, skipped, err := r.build(ctx, k)
	now := r.now()
	r.mu.Lock()
	defer r.mu.Unlock()
	e.triedAt = now
	if err != nil {
		e.snap.err = err
		slog.Debug("swarm route: read tasks", "cluster", k.cluster, "service", k.service, "err", err)
		return
	}
	e.snap = snapshot{readAt: now, nodes: nodes, skipped: skipped}
	live := map[string]bool{}
	for _, n := range nodes {
		live[n.id] = true
	}
	for id := range e.nodeErr {
		if !live[id] {
			delete(e.nodeErr, id)
		}
	}
}

func (r *Router) build(ctx context.Context, k key) ([]node, []proxy.SwarmSkippedNode, error) {
	c, err := r.clusters.Get(ctx, k.cluster)
	if err != nil {
		if errors.Is(err, clusters.ErrNotFound) {
			return nil, nil, errors.New("the cluster no longer exists")
		}
		slog.Warn("swarm route: read cluster", "cluster", k.cluster, "err", err)
		return nil, nil, errors.New("the cluster can't be read")
	}
	readHost, err := r.clusters.ReadHost(ctx, k.cluster)
	if err != nil {
		return nil, nil, errors.New("cluster unreachable: no manager answers")
	}
	// The task list decides which containers a grant names, so it must come
	// from a manager that proved its node identity; read-only views may
	// fall back to an unproven origin, routing may not.
	if !verifiedManager(c, readHost) {
		return nil, nil, errors.New("cluster unreachable: no verified manager answers")
	}
	svc, err := r.swarm.SwarmService(ctx, readHost, k.service)
	if errors.Is(err, agents.ErrSwarmServiceNotFound) || err == nil && svc.Name != k.service {
		return nil, nil, fmt.Errorf("service %s not found in the cluster", k.service)
	}
	if err != nil {
		return nil, nil, errors.New("cluster unreachable: reading the service failed")
	}
	list, err := r.swarm.SwarmTasks(ctx, readHost, svc.ID)
	if err != nil {
		return nil, nil, errors.New("cluster unreachable: reading the tasks failed")
	}
	byNode := map[string][]string{}
	for _, t := range list.Tasks {
		if t.ServiceID != svc.ID || t.DesiredState != "running" || t.State != "running" ||
			t.NodeID == "" || !containerID.MatchString(t.ContainerID) {
			continue
		}
		byNode[t.NodeID] = append(byNode[t.NodeID], t.ContainerID)
	}
	members := map[string]clusters.Member{}
	for _, m := range c.Members {
		members[m.NodeID] = m
	}
	hostnames := map[string]string{}
	if known, _, ok := r.clusters.LastNodes(k.cluster); ok {
		for _, n := range known {
			hostnames[n.ID] = n.Hostname
		}
	}
	var nodes []node
	var skipped []proxy.SwarmSkippedNode
	for _, id := range slices.Sorted(maps.Keys(byNode)) {
		tasks := byNode[id]
		slices.Sort(tasks)
		m, linked := members[id]
		reason := r.unusable(m, linked)
		if reason != "" {
			skipped = append(skipped, proxy.SwarmSkippedNode{NodeID: id, HostID: m.HostID, Hostname: hostnames[id],
				Tasks: len(tasks), Reason: reason})
			continue
		}
		nodes = append(nodes, node{id: id, host: m.HostID, hostname: hostnames[id],
			tasks: tasks[:min(len(tasks), tunnel.MaxGrantTasks)]})
	}
	return nodes, skipped, nil
}

func verifiedManager(c clusters.Cluster, hostID string) bool {
	for _, m := range c.Members {
		if m.HostID == hostID {
			return m.Role == clusters.RoleManager && m.Verified
		}
	}
	return false
}

// unusable says why the node of member m can't carry connections, or "".
// Only members that proved their node identity are used: the grant names
// the node, but traffic must never go to an agent that merely claims it.
func (r *Router) unusable(m clusters.Member, linked bool) string {
	switch {
	case !linked:
		return ReasonNoAgent
	case !m.Verified:
		return ReasonUnverified
	case m.HostID == localHost:
		if r.local == nil {
			return ReasonLocalDocker
		}
		return ""
	}
	switch err := r.agents.SwarmTunnelReady(m.HostID); {
	case err == nil:
		return ""
	case errors.Is(err, agents.ErrTunnelNoSwarm):
		return ReasonAgentOld
	default:
		return ReasonAgentOff
	}
}

// current returns k's usable nodes, reading the task list first when there
// is none yet. A failed first read is not repeated inline before
// refreshAfterFailure: connections from outside must not turn into a
// stream of manager reads.
func (r *Router) current(ctx context.Context, k key) ([]node, error) {
	e := r.entry(k, true)
	if r.needsRead(e) {
		e.reading.Lock()
		if r.needsRead(e) {
			r.read(ctx, k, e)
		}
		e.reading.Unlock()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	s := e.snap
	if s.readAt.IsZero() || r.now().Sub(s.readAt) > staleAfter {
		if s.err != nil {
			return nil, proxy.TargetError{Reason: s.err.Error()}
		}
		return nil, proxy.TargetError{Reason: "cluster unreachable"}
	}
	if len(s.nodes) == 0 {
		if len(s.skipped) > 0 {
			return nil, proxy.TargetError{Reason: "no running task on a node the proxy can reach: " + s.skipped[0].Reason}
		}
		return nil, proxy.TargetError{Reason: "the service has no running task"}
	}
	// Fewest open connections first; equal ones rotate.
	out := slices.Clone(s.nodes)
	start := int(r.rr.Add(1) % uint64(len(out))) //nolint:gosec // len > 0
	out = append(out[start:], out[:start]...)
	slices.SortStableFunc(out, func(a, b node) int { return cmp.Compare(r.active[a.host], r.active[b.host]) })
	return out, nil
}

func (r *Router) needsRead(e *entry) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return e.snap.readAt.IsZero() && (e.triedAt.IsZero() || r.now().Sub(e.triedAt) >= refreshAfterFailure)
}

// DialSwarm opens a connection to one of t's running tasks. A node whose
// dial fails is followed by the next, before any byte is sent; ctx bounds
// all tries.
func (r *Router) DialSwarm(ctx context.Context, t proxy.SwarmTarget) (net.Conn, error) {
	k := keyOf(t)
	nodes, err := r.current(ctx, k)
	if err != nil {
		return nil, err
	}
	var last error
	for _, n := range nodes {
		st := tunnel.SwarmTarget{Cluster: t.Cluster, Node: n.id, Service: t.Service, Tasks: n.tasks}
		// Counted from the start of the dial, so connections opened at the
		// same moment don't all pick the same node.
		done := r.open(n.host)
		var c net.Conn
		if n.host == localHost {
			c, err = r.local.Dial(ctx, st, t.Port)
		} else {
			c, err = r.agents.DialSwarm(ctx, n.host, st, t.Port)
		}
		if err == nil {
			r.nodeOK(k, n.id)
			return &trackedConn{Conn: c, done: done}, nil
		}
		done()
		last = err
		r.nodeFailed(k, n.id, err)
		if ctx.Err() != nil {
			break
		}
	}
	return nil, last
}

func (r *Router) nodeOK(k key, id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if e := r.entries[k]; e != nil {
		delete(e.nodeErr, id)
	}
}

// nodeFailed records the failure and asks for a fresh task list, at most
// once per refreshAfterFailure: the task may have moved.
func (r *Router) nodeFailed(k key, id string, err error) {
	r.mu.Lock()
	e := r.entries[k]
	kick := false
	if e != nil {
		e.nodeErr[id] = reason(err)
		if now := r.now(); now.After(e.refreshAfter) {
			e.refreshAfter = now.Add(refreshAfterFailure)
			kick = true
		}
	}
	r.mu.Unlock()
	if kick {
		select {
		case r.kick <- k:
		default:
		}
	}
}

// reason is the fixed text shown for a failed dial; Docker's own errors
// stay in the log.
func reason(err error) string {
	var refused tunnel.DialRefused
	var target proxy.TargetError
	switch {
	case errors.As(err, &refused):
		return refused.Error()
	case errors.As(err, &target):
		return target.Reason
	case errors.Is(err, tunnel.ErrNoSession), errors.Is(err, tunnel.ErrBusy), errors.Is(err, agents.ErrTunnelNoSwarm):
		return err.Error()
	case errors.Is(err, agents.ErrAgentGone):
		return ReasonAgentOff
	case errors.Is(err, context.DeadlineExceeded):
		return "the agent did not answer in time"
	}
	return "the tunnel to the node is not available"
}

// Status describes where t's connections can go.
func (r *Router) Status(t proxy.SwarmTarget) *proxy.SwarmStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := &proxy.SwarmStatus{Nodes: []proxy.SwarmRouteNode{}, Skipped: []proxy.SwarmSkippedNode{}}
	e := r.entries[keyOf(t)]
	if e == nil {
		return st
	}
	s := e.snap
	if !s.readAt.IsZero() {
		at := s.readAt.UTC()
		st.SnapshotAt = &at
	}
	if s.err != nil {
		st.Error = s.err.Error()
	}
	for _, n := range s.nodes {
		st.Nodes = append(st.Nodes, proxy.SwarmRouteNode{NodeID: n.id, HostID: n.host, Hostname: n.hostname,
			Tasks: len(n.tasks), Active: r.active[n.host], LastError: e.nodeErr[n.id]})
	}
	st.Skipped = append(st.Skipped, s.skipped...)
	return st
}

// open counts a connection on host; the returned func ends it.
func (r *Router) open(host string) func() {
	r.mu.Lock()
	r.active[host]++
	r.mu.Unlock()
	return func() {
		r.mu.Lock()
		r.active[host]--
		if r.active[host] <= 0 {
			delete(r.active, host)
		}
		r.mu.Unlock()
	}
}

type trackedConn struct {
	net.Conn
	once sync.Once
	done func()
}

// CloseWrite keeps half-close working through the wrapper.
func (c *trackedConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}

func (c *trackedConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.done)
	return err
}
