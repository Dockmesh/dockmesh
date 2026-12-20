package handlers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/clusters"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/stacklock"
)

// swarmJoinOps is what a worker join needs from the host registry.
type swarmJoinOps interface {
	List(ctx context.Context) ([]host.Info, error)
	CurrentDaemonInfo(ctx context.Context, id string) (*agents.DaemonInfo, error)
	SwarmNodeList(ctx context.Context, id string) (agents.SwarmNodesResp, error)
	SwarmJoinSupport(id string) error
	NetProbe(ctx context.Context, id string, req agents.NetProbeReq) (agents.NetProbeResp, error)
	SwarmJoinToken(ctx context.Context, id string) (agents.SwarmJoinTokenResp, error)
	SwarmJoin(ctx context.Context, id string, req agents.SwarmJoinReq) (agents.SwarmJoinResp, error)
}

func (h *Handlers) swarmJoiner() swarmJoinOps {
	if a, ok := h.swarm().(swarmJoinOps); ok {
		return a
	}
	return h.Hosts
}

// Why a host can't join, in the preview's refused field.
const (
	joinRefuseOffline    = "host_offline"
	joinRefuseAgentOld   = "agent_too_old"
	joinRefuseUnknown    = "state_unknown"
	joinRefuseInSwarm    = "in_swarm"
	joinRefuseNotLinux   = "not_linux"
	joinRefuseNoManagers = "no_managers"
	joinRefusePorts      = "ports_closed"
)

const msgAgentOffline = "the agent of this host is offline"

// joinReadyWait bounds the wait for a joined node to be ready.
const joinReadyWait = 60 * time.Second

type joinRequest struct {
	HostID        string `json:"host_id"`
	AdvertiseAddr string `json:"advertise_addr,omitempty"`
	DataPathAddr  string `json:"data_path_addr,omitempty"`
}

// joinCheck is one TCP connect from the joining host to a manager.
type joinCheck struct {
	Manager string `json:"manager,omitempty"`
	Addr    string `json:"addr"`
	Port    int    `json:"port"`
	OK      bool   `json:"ok"`
	Error   string `json:"error,omitempty"`
}

type joinWarning struct {
	Code string `json:"code"`
	Text string `json:"text"`
}

type joinPreview struct {
	ClusterID string `json:"cluster_id"`
	HostID    string `json:"host_id"`
	HostName  string `json:"host_name"`
	// Manager is the host the token is read through.
	Manager  string        `json:"manager,omitempty"`
	Checks   []joinCheck   `json:"checks"`
	UDPPorts []int         `json:"udp_ports"`
	Warnings []joinWarning `json:"warnings"`
	Refused  string        `json:"refused,omitempty"`
	Reason   string        `json:"reason,omitempty"`

	remotes []string
}

type joinResponse struct {
	ClusterID string `json:"cluster_id"`
	HostID    string `json:"host_id"`
	NodeID    string `json:"node_id,omitempty"`
	Hostname  string `json:"hostname,omitempty"`
	State     string `json:"state,omitempty"`
	Role      string `json:"role,omitempty"`
	Ready     bool   `json:"ready"`
	Linked    bool   `json:"linked"`
	Verified  bool   `json:"verified"`
}

// joinCandidate is a host listed in the join wizard; Refused says why it
// can't join.
type joinCandidate struct {
	HostID   string `json:"host_id"`
	HostName string `json:"host_name"`
	Kind     string `json:"kind"`
	Refused  string `json:"refused,omitempty"`
	Reason   string `json:"reason,omitempty"`
}

func refuseJoin(p *joinPreview, code, reason string) {
	if p.Refused == "" {
		p.Refused, p.Reason = code, reason
	}
}

// hostJoinState checks whether host id can join: reachable through a
// Dockmesh agent (or the server's own daemon) with the join frames,
// Linux, and in no Swarm. code is "" when it can.
func (h *Handlers) hostJoinState(ctx context.Context, id string) (info *agents.DaemonInfo, code, reason string) {
	ops := h.swarmJoiner()
	if err := ops.SwarmJoinSupport(id); err != nil {
		switch {
		case errors.Is(err, host.ErrAgentNoSwarmJoin), errors.Is(err, host.ErrAgentNoNetProbe):
			return nil, joinRefuseAgentOld, "the agent on this host is too old to join a Swarm through Dockmesh; update it"
		case errors.Is(err, host.ErrNoDocker):
			return nil, joinRefuseOffline, "Docker on this host can't be reached"
		}
		return nil, joinRefuseOffline, msgAgentOffline
	}
	hctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	info, err := ops.CurrentDaemonInfo(hctx, id)
	info = info.Sanitize()
	if err != nil || info == nil || info.Swarm == nil {
		return info, joinRefuseUnknown, "the host's Swarm state can't be read"
	}
	if info.Swarm.NodeState != "inactive" {
		return info, joinRefuseInSwarm, "the host is already part of a Swarm (state " + info.Swarm.NodeState + "); only hosts outside any Swarm can join"
	}
	if info.OS != "linux" {
		return info, joinRefuseNotLinux, "only Linux hosts can join a Swarm through Dockmesh"
	}
	return info, "", ""
}

func joinInput(w http.ResponseWriter, r *http.Request) (joinRequest, bool) {
	var req joinRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return req, false
	}
	req.AdvertiseAddr = strings.TrimSpace(req.AdvertiseAddr)
	req.DataPathAddr = strings.TrimSpace(req.DataPathAddr)
	if req.HostID == "" || len(req.HostID) > 128 {
		writeError(w, http.StatusBadRequest, "host_id is required")
		return req, false
	}
	if !agents.ValidJoinAddr(req.AdvertiseAddr, true) {
		writeError(w, http.StatusBadRequest, "invalid advertise address: an IP address, IP:port or interface name")
		return req, false
	}
	if !agents.ValidJoinAddr(req.DataPathAddr, false) {
		writeError(w, http.StatusBadRequest, "invalid data path address: an IP address or interface name")
		return req, false
	}
	return req, true
}

// managerTarget is one manager the joining host must reach.
type managerTarget struct {
	hostname string
	ap       netip.AddrPort
	engine   string
}

// joinManagers lists the reachable managers of nodes with their join
// address, at most agents.MaxJoinRemotes.
func joinManagers(nodes []agents.SwarmNode) []managerTarget {
	var out []managerTarget
	for _, n := range nodes {
		if n.Role != clusters.RoleManager || n.Reachability != "reachable" || n.ManagerAddr == "" {
			continue
		}
		ap, err := netip.ParseAddrPort(n.ManagerAddr)
		if err != nil || !agents.RoutableAddr(ap.Addr()) {
			continue
		}
		out = append(out, managerTarget{hostname: n.Hostname, ap: ap, engine: n.EngineVersion})
		if len(out) == agents.MaxJoinRemotes {
			break
		}
	}
	return out
}

func engineMajor(v string) string {
	major, _, _ := strings.Cut(strings.TrimPrefix(v, "v"), ".")
	if _, err := strconv.Atoi(major); err != nil {
		return ""
	}
	return major
}

// previewJoin checks everything a join of req.HostID needs, through the
// first verified manager that answers: the host's state, the managers'
// addresses and a TCP probe of 2377 and 7946 from the host to each.
// ok is false after an error was written.
func (h *Handlers) previewJoin(w http.ResponseWriter, r *http.Request, clusterID string, req joinRequest) (joinPreview, bool) {
	ctx := r.Context()
	p := joinPreview{ClusterID: clusterID, HostID: req.HostID, Checks: []joinCheck{}, Warnings: []joinWarning{}}
	if h.Clusters == nil || h.Hosts == nil && h.SwarmOps == nil {
		writeError(w, http.StatusServiceUnavailable, "clusters are not available")
		return p, false
	}
	if !middleware.AllowedOn(ctx, rbac.PermHostsUpdate, h.hostScopeReq(req.HostID)) {
		h.denyPerm(w, r, rbac.PermHostsUpdate, "joining a host to a cluster needs Hosts: Manage on that host")
		return p, false
	}
	c, err := h.Clusters.Get(ctx, clusterID)
	if err != nil {
		writeClusterReadError(w, err)
		return p, false
	}
	if c.Status != nil && (c.Status.State == clusters.StateNoQuorum || c.Status.State == clusters.StateUnreachable) {
		refused := refuseNoQuorum
		msg := "the cluster has no quorum; no node can join until a majority of managers is back"
		if c.Status.State == clusters.StateUnreachable {
			refused, msg = refuseUnreachable, "no manager of the cluster can be reached; no node can join now"
		}
		writeJSON(w, http.StatusConflict, map[string]string{"error": msg, "code": "swarm_join_refused", "refused": refused})
		return p, false
	}
	ops := h.swarmJoiner()
	list, err := ops.List(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "list hosts failed")
		return p, false
	}
	i := slices.IndexFunc(list, func(hi host.Info) bool { return hi.ID == req.HostID })
	if i < 0 {
		writeError(w, http.StatusNotFound, "host not found")
		return p, false
	}
	p.HostName = list[i].Name
	if slices.ContainsFunc(c.Members, func(m clusters.Member) bool { return m.HostID == req.HostID }) {
		refuseJoin(&p, joinRefuseInSwarm, "the host is already a node of this cluster")
	}
	info, code, reason := h.hostJoinState(ctx, req.HostID)
	if code != "" {
		refuseJoin(&p, code, reason)
	}

	managers, err := h.Clusters.WriteHosts(ctx, clusterID)
	if err != nil {
		writeSwarmNodeError(w, err)
		return p, false
	}
	var nodes agents.SwarmNodesResp
	for _, m := range managers {
		nodes, err = ops.SwarmNodeList(ctx, m)
		if err == nil {
			p.Manager = m
			break
		}
	}
	if err != nil {
		writeSwarmNodeError(w, err)
		return p, false
	}
	if err := ops.SwarmJoinSupport(p.Manager); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "the manager agent is too old to hand out a join token; update it", "code": "agent_too_old",
		})
		return p, false
	}
	udp := uint32(agents.SwarmDataPathPort)
	if nodes.DataPathPort != 0 {
		udp = nodes.DataPathPort
	}
	p.UDPPorts = []int{agents.SwarmGossipPort, int(udp)}

	targets := joinManagers(nodes.Nodes)
	if len(targets) == 0 {
		refuseJoin(&p, joinRefuseNoManagers, "no reachable manager reports an address to join")
	}
	var probe agents.NetProbeReq
	hostMajor := ""
	if info != nil {
		hostMajor = engineMajor(info.EngineVersion)
	}
	for _, m := range targets {
		p.remotes = append(p.remotes, m.ap.String())
		addr := m.ap.Addr().String()
		if int(m.ap.Port()) == agents.SwarmManagerPort {
			probe.Targets = append(probe.Targets, agents.NetProbeTarget{Addr: addr, Port: agents.SwarmManagerPort})
		} else {
			p.Warnings = append(p.Warnings, joinWarning{Code: "manager_port_unchecked",
				Text: fmt.Sprintf("manager %s listens on port %d; Dockmesh only checks 2377, so make sure that port is open", m.hostname, m.ap.Port())})
		}
		probe.Targets = append(probe.Targets, agents.NetProbeTarget{Addr: addr, Port: agents.SwarmGossipPort})
		if mgrMajor := engineMajor(m.engine); hostMajor != "" && mgrMajor != "" && hostMajor != mgrMajor {
			p.Warnings = append(p.Warnings, joinWarning{Code: "engine_version",
				Text: fmt.Sprintf("Docker %s on this host, %s on manager %s; Swarm nodes should run the same major version", info.EngineVersion, m.engine, m.hostname)})
		}
	}
	if p.Refused != "" || len(probe.Targets) == 0 {
		return p, true
	}
	res, err := ops.NetProbe(ctx, req.HostID, probe)
	if err != nil {
		refuseJoin(&p, joinRefuseUnknown, "the port check on the host failed: "+agents.AgentText(err.Error()))
		return p, true
	}
	byAddr := map[string]string{}
	for _, m := range targets {
		byAddr[m.ap.Addr().String()] = m.hostname
	}
	for _, c := range res.Results {
		p.Checks = append(p.Checks, joinCheck{Manager: byAddr[c.Addr], Addr: c.Addr, Port: c.Port, OK: c.OK, Error: c.Error})
		if !c.OK {
			refuseJoin(&p, joinRefusePorts, fmt.Sprintf("the host can't open TCP %s (%s): %s",
				netip.AddrPortFrom(netip.MustParseAddr(c.Addr), uint16(c.Port)), byAddr[c.Addr], c.Error)) //nolint:gosec // G115: probe ports are 2377 or 7946
		}
	}
	return p, true
}

// ClusterJoinCandidates lists the hosts a worker join could take, each
// with the reason it can't when that is so.
//
//	GET /api/v1/clusters/{id}/nodes/join/candidates
func (h *Handlers) ClusterJoinCandidates(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if h.Clusters == nil || h.Hosts == nil && h.SwarmOps == nil {
		writeError(w, http.StatusServiceUnavailable, "clusters are not available")
		return
	}
	c, err := h.Clusters.Get(ctx, chi.URLParam(r, "id"))
	if err != nil {
		writeClusterReadError(w, err)
		return
	}
	list, err := h.swarmJoiner().List(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "list hosts failed")
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	member := map[string]bool{}
	for _, m := range c.Members {
		member[m.HostID] = true
	}
	var (
		mu  sync.Mutex
		wg  sync.WaitGroup
		sem = make(chan struct{}, 8)
		out = []joinCandidate{}
	)
	for _, hi := range list {
		if member[hi.ID] || !middleware.AllowedOn(ctx, rbac.PermHostsUpdate, h.hostScopeReq(hi.ID)) {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			cand := joinCandidate{HostID: hi.ID, HostName: hi.Name, Kind: hi.Kind}
			if hi.Status == "offline" {
				cand.Refused, cand.Reason = joinRefuseOffline, msgAgentOffline
			} else {
				_, cand.Refused, cand.Reason = h.hostJoinState(ctx, hi.ID)
			}
			mu.Lock()
			out = append(out, cand)
			mu.Unlock()
		}()
	}
	wg.Wait()
	slices.SortFunc(out, func(a, b joinCandidate) int { return strings.Compare(a.HostName, b.HostName) })
	writeJSON(w, http.StatusOK, out)
}

// ClusterJoinPreview checks whether a host can join the cluster as a
// worker: its state, the managers it would join through and whether it
// reaches them on TCP 2377 and 7946.
//
//	POST /api/v1/clusters/{id}/nodes/join/preview
func (h *Handlers) ClusterJoinPreview(w http.ResponseWriter, r *http.Request) {
	req, ok := joinInput(w, r)
	if !ok {
		return
	}
	p, ok := h.previewJoin(w, r, chi.URLParam(r, "id"), req)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, p)
}

// JoinClusterNode makes a host a worker of the cluster: the preview's
// checks again, the worker token read on a manager and handed to the
// host's agent, then a wait for the node to be ready and linked. The
// token never leaves this request.
//
//	POST /api/v1/clusters/{id}/nodes/join
func (h *Handlers) JoinClusterNode(w http.ResponseWriter, r *http.Request) {
	req, ok := joinInput(w, r)
	if !ok {
		return
	}
	clusterID := chi.URLParam(r, "id")
	if h.StackLocks == nil {
		writeError(w, http.StatusServiceUnavailable, "locks are not available")
		return
	}
	release, err := h.StackLocks.TryLock(stacklock.ClusterKey(clusterID, "nodes"), stacklock.OpNodeJoin)
	if err != nil {
		writeStackBusy(w, err)
		return
	}
	defer release()
	hostRelease, err := h.StackLocks.TryLock(stacklock.JoinKey(req.HostID), stacklock.OpNodeJoin)
	if err != nil {
		writeStackBusy(w, err)
		return
	}
	defer hostRelease()
	p, ok := h.previewJoin(w, r, clusterID, req)
	if !ok {
		return
	}
	if p.Refused != "" {
		writeJSON(w, http.StatusConflict, map[string]any{"error": p.Reason, "code": "swarm_join_refused", "refused": p.Refused, "preview": p})
		return
	}
	ctx := context.WithoutCancel(r.Context())
	details := map[string]any{
		"host": req.HostID, "host_name": p.HostName, "manager": p.Manager,
		"advertise_addr": req.AdvertiseAddr, "data_path_addr": req.DataPathAddr,
		"checks": len(p.Checks), "checks_ok": countChecksOK(p.Checks),
	}
	fail := func(status int, code, msg string) {
		details["error"] = msg
		h.auditDetached(r, audit.ActionClusterNodeJoin, clusterID, details)
		writeJSON(w, status, map[string]string{"error": msg, "code": code})
	}
	ops := h.swarmJoiner()
	tok, err := ops.SwarmJoinToken(ctx, p.Manager)
	if err != nil {
		fail(http.StatusBadGateway, "swarm_join_token", "the join token could not be read on the manager: "+agents.AgentText(err.Error()))
		return
	}
	joined, err := ops.SwarmJoin(ctx, req.HostID, agents.SwarmJoinReq{
		Token: tok.Token, RemoteAddrs: p.remotes, AdvertiseAddr: req.AdvertiseAddr, DataPathAddr: req.DataPathAddr,
	})
	if err != nil {
		msg := agents.AgentText(err.Error())
		switch {
		case strings.Contains(msg, agents.ErrAdvertiseAddr):
			fail(http.StatusUnprocessableEntity, "swarm_join_advertise_addr",
				"Docker could not choose the address this host advertises to the Swarm; set the advertise address. "+msg)
		case errors.Is(err, host.ErrJoinUnknown):
			fail(http.StatusBadGateway, "swarm_join_unknown", msg)
		case errors.Is(err, agents.ErrSwarmWriteRefused):
			fail(http.StatusConflict, "swarm_join_refused", msg)
		default:
			fail(http.StatusBadGateway, "swarm_join_failed", "the host could not join: "+msg)
		}
		return
	}
	out := joinResponse{ClusterID: clusterID, HostID: req.HostID, NodeID: joined.NodeID, State: joined.NodeState}
	h.waitJoinReady(ctx, p.Manager, req.HostID, &out)
	if out.Ready {
		rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		if err := h.Clusters.Reconcile(rctx); err != nil {
			slog.Warn("cluster reconcile after join", "cluster", clusterID, "err", err)
		}
		cancel()
		if c, err := h.Clusters.Get(ctx, clusterID); err == nil {
			for _, m := range c.Members {
				if m.HostID == req.HostID {
					out.Linked, out.Verified = true, m.Verified
				}
			}
		}
	}
	details["node"], details["ready"], details["linked"] = out.NodeID, out.Ready, out.Linked
	if out.Role != "" && out.Role != clusters.RoleWorker {
		details["role"] = out.Role
		slog.Warn("a joined node is not a worker", "cluster", clusterID, "host", req.HostID, "role", out.Role)
	}
	h.auditDetached(r, audit.ActionClusterNodeJoin, clusterID, details)
	writeJSON(w, http.StatusOK, out)
}

// waitJoinReady polls the manager's node list until the joined node is
// ready or joinReadyWait passed. A join dockerd left pending has no node
// id yet; it is read from the host until one shows up.
func (h *Handlers) waitJoinReady(ctx context.Context, manager, hostID string, out *joinResponse) {
	wait, poll := joinReadyWait, 2*time.Second
	if h.joinPoll > 0 {
		wait, poll = h.joinPoll*30, h.joinPoll
	}
	deadline := time.Now().Add(wait)
	ops := h.swarmJoiner()
	for {
		if out.NodeID == "" {
			hctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			if info, err := ops.CurrentDaemonInfo(hctx, hostID); err == nil {
				if info = info.Sanitize(); info != nil && info.Swarm != nil {
					out.NodeID = info.Swarm.NodeID
				}
			}
			cancel()
		}
		if out.NodeID != "" {
			hctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			list, err := ops.SwarmNodeList(hctx, manager)
			cancel()
			if err == nil {
				for _, n := range list.Nodes {
					if n.ID == out.NodeID {
						out.Hostname, out.State, out.Role = n.Hostname, n.State, n.Role
						out.Ready = n.State == "ready" && n.Role == clusters.RoleWorker
					}
				}
			}
		}
		if out.Ready || time.Now().After(deadline) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(poll):
		}
	}
}

func countChecksOK(list []joinCheck) int {
	n := 0
	for _, c := range list {
		if c.OK {
			n++
		}
	}
	return n
}
