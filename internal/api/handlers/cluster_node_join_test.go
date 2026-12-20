package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/clusters"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/rbac"
)

const joinTestToken = "SWMTKN-1-3pu6hszjas19xyp7ghgosyx9k8atbfcr8p2is99znpy26u2lkl-1awxwuwd3z9j1z3puu7rcgdbx"

// joinHosts is a host registry in which a2 can join the Swarm local
// manages: it serves the cluster service and the join handlers alike.
type joinHosts struct {
	*fakeSwarm
	mu        sync.Mutex
	info      map[string]*agents.DaemonInfo
	nodes     []agents.SwarmNode
	old       map[string]bool
	closed    map[string]bool
	joinErr   error
	joinReady bool
	joinRole  string
	probes    []agents.NetProbeReq
	joins     []agents.SwarmJoinReq
	tokens    int
}

func newJoinHosts(f *fakeSwarm) *joinHosts {
	return &joinHosts{
		fakeSwarm: f,
		info: map[string]*agents.DaemonInfo{
			"local": {OS: "linux", EngineVersion: "27.3.1", Swarm: &agents.SwarmState{NodeID: "n1", NodeState: "active", Role: "manager", ClusterID: "c1"}},
			"a1":    {OS: "linux", Swarm: &agents.SwarmState{NodeID: "n2", NodeState: "active", Role: "worker"}},
			"a2":    {OS: "linux", EngineVersion: "28.0.1", Swarm: &agents.SwarmState{NodeState: "inactive"}},
			"a3":    {OS: "windows", Swarm: &agents.SwarmState{NodeState: "inactive"}},
		},
		nodes: []agents.SwarmNode{
			{ID: "n1", Hostname: "m1", Role: "manager", State: "ready", Leader: true, Reachability: "reachable", Addr: "10.0.0.1", ManagerAddr: "10.0.0.1:2377", EngineVersion: "27.3.1"},
			{ID: "n2", Hostname: "w1", Role: "worker", State: "ready", Addr: "10.0.0.2"},
		},
		old:       map[string]bool{},
		closed:    map[string]bool{},
		joinReady: true,
	}
}

func (j *joinHosts) List(context.Context) ([]host.Info, error) {
	return []host.Info{{ID: "local", Name: "Local", Kind: "local"}, {ID: "a1", Name: "w1", Kind: "agent"},
		{ID: "a2", Name: "solo", Kind: "agent"}, {ID: "a3", Name: "win", Kind: "agent"}}, nil
}

func (j *joinHosts) DaemonInfo(_ context.Context, id string) (*agents.DaemonInfo, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if i, ok := j.info[id]; ok {
		cp := *i
		sw := *i.Swarm
		cp.Swarm = &sw
		return &cp, nil
	}
	return nil, agents.ErrNotFound
}

func (j *joinHosts) CurrentDaemonInfo(ctx context.Context, id string) (*agents.DaemonInfo, error) {
	return j.DaemonInfo(ctx, id)
}

func (j *joinHosts) SwarmNodeList(_ context.Context, id string) (agents.SwarmNodesResp, error) {
	if id != "local" {
		return agents.SwarmNodesResp{}, errors.New("not a manager")
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	return agents.SwarmNodesResp{Nodes: append([]agents.SwarmNode(nil), j.nodes...)}, nil
}

func (j *joinHosts) SwarmProve(context.Context, string, agents.SwarmProveReq) (agents.SwarmProveResp, error) {
	return agents.SwarmProveResp{}, host.ErrAgentNoSwarmProve
}
func (j *joinHosts) JoinedAt(string) time.Time { return time.Now() }
func (j *joinHosts) RemoteIP(string) string    { return "" }

func (j *joinHosts) SwarmJoinSupport(id string) error {
	if j.old[id] {
		return host.ErrAgentNoSwarmJoin
	}
	return nil
}

func (j *joinHosts) NetProbe(_ context.Context, _ string, req agents.NetProbeReq) (agents.NetProbeResp, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.probes = append(j.probes, req)
	var out agents.NetProbeResp
	for _, t := range req.Targets {
		r := agents.NetProbeResult{Addr: t.Addr, Port: t.Port, OK: true}
		if j.closed[t.Addr] {
			r.OK, r.Error = false, agents.ProbeErrTimeout
		}
		out.Results = append(out.Results, r)
	}
	return out, nil
}

func (j *joinHosts) SwarmJoinToken(context.Context, string) (agents.SwarmJoinTokenResp, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.tokens++
	return agents.SwarmJoinTokenResp{Token: joinTestToken}, nil
}

func (j *joinHosts) SwarmJoin(_ context.Context, id string, req agents.SwarmJoinReq) (agents.SwarmJoinResp, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.joins = append(j.joins, req)
	if j.joinErr != nil {
		return agents.SwarmJoinResp{}, j.joinErr
	}
	j.info[id].Swarm = &agents.SwarmState{NodeID: "n3", NodeState: "active", Role: "worker"}
	state := "unknown"
	if j.joinReady {
		state = "ready"
	}
	role := "worker"
	if j.joinRole != "" {
		role = j.joinRole
	}
	j.nodes = append(j.nodes, agents.SwarmNode{ID: "n3", Hostname: "solo", Role: role, State: state})
	return agents.SwarmJoinResp{NodeID: "n3", NodeState: "active"}, nil
}

func newJoinEnv(t *testing.T) (*swarmDeployEnv, *joinHosts) {
	t.Helper()
	e := newSwarmDeployEnv(t)
	j := newJoinHosts(e.fake)
	e.h.SwarmOps = j
	e.h.Clusters = clusters.New(e.db, j)
	e.h.joinPoll = time.Millisecond
	e.h.Audit = audit.NewService(e.db, "")
	if err := e.h.Clusters.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.router.Group(func(r chi.Router) {
		r.Use(middleware.NewAuth(e.h.Auth))
		r.Use(e.h.ClusterScope)
		r.With(middleware.RequirePerm(rbac.PermClustersNodes)).Get("/api/v1/clusters/{id}/nodes/join/candidates", e.h.ClusterJoinCandidates)
		r.With(middleware.RequirePerm(rbac.PermClustersNodes)).Post("/api/v1/clusters/{id}/nodes/join/preview", e.h.ClusterJoinPreview)
		r.With(middleware.RequirePerm(rbac.PermClustersNodes)).Post("/api/v1/clusters/{id}/nodes/join", e.h.JoinClusterNode)
	})
	e.user("root2", "admin")
	return e, j
}

func (e *swarmDeployEnv) joinPreview(user string, req joinRequest) (int, joinPreview, string) {
	rr := e.do(http.MethodPost, "/api/v1/clusters/c1/nodes/join/preview", e.login(user).AccessToken, req)
	var out joinPreview
	_ = json.Unmarshal(rr.Body.Bytes(), &out)
	return rr.Code, out, rr.Body.String()
}

func (e *swarmDeployEnv) join(user string, req joinRequest) (int, joinResponse, string) {
	rr := e.do(http.MethodPost, "/api/v1/clusters/c1/nodes/join", e.login(user).AccessToken, req)
	var out joinResponse
	_ = json.Unmarshal(rr.Body.Bytes(), &out)
	return rr.Code, out, rr.Body.String()
}

func TestJoinPreview(t *testing.T) {
	cases := []struct {
		name    string
		host    string
		setup   func(*joinHosts)
		refused string
	}{
		{name: "inactive linux host", host: "a2"},
		{name: "host in the swarm", host: "a1", refused: joinRefuseInSwarm},
		{name: "windows host", host: "a3", refused: joinRefuseNotLinux},
		{name: "old agent", host: "a2", setup: func(j *joinHosts) { j.old["a2"] = true }, refused: joinRefuseAgentOld},
		{name: "closed port", host: "a2", setup: func(j *joinHosts) { j.closed["10.0.0.1"] = true }, refused: joinRefusePorts},
		{name: "no manager address", host: "a2", setup: func(j *joinHosts) { j.nodes[0].ManagerAddr = "" }, refused: joinRefuseNoManagers},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, j := newJoinEnv(t)
			if tc.setup != nil {
				tc.setup(j)
			}
			code, p, body := e.joinPreview("root2", joinRequest{HostID: tc.host})
			if code != http.StatusOK || p.Refused != tc.refused {
				t.Fatalf("%d refused %q: %s", code, p.Refused, body)
			}
			if j.tokens != 0 {
				t.Fatal("a preview read the join token")
			}
			if tc.refused == "" {
				if len(p.Checks) != 2 || p.Checks[0].Port != 2377 || p.Checks[1].Port != 7946 || !p.Checks[0].OK || p.Manager != "local" {
					t.Fatalf("checks %+v", p)
				}
				if len(p.UDPPorts) != 2 || p.UDPPorts[0] != 7946 || p.UDPPorts[1] != 4789 {
					t.Fatalf("udp ports %v", p.UDPPorts)
				}
				if len(p.Warnings) != 1 || p.Warnings[0].Code != "engine_version" {
					t.Fatalf("warnings %+v", p.Warnings)
				}
			}
			if tc.refused == joinRefusePorts && !strings.Contains(p.Reason, "10.0.0.1:2377") {
				t.Fatalf("reason %q", p.Reason)
			}
		})
	}
}

func TestJoinLinksTheHostAndKeepsTheTokenInside(t *testing.T) {
	e, j := newJoinEnv(t)
	code, out, body := e.join("root2", joinRequest{HostID: "a2", AdvertiseAddr: "10.0.0.9"})
	if code != http.StatusOK || !out.Ready || !out.Linked || out.NodeID != "n3" || out.Hostname != "solo" {
		t.Fatalf("%d %+v: %s", code, out, body)
	}
	if len(j.joins) != 1 {
		t.Fatalf("%d joins", len(j.joins))
	}
	req := j.joins[0]
	if req.Token != joinTestToken || len(req.RemoteAddrs) != 1 || req.RemoteAddrs[0] != "10.0.0.1:2377" || req.AdvertiseAddr != "10.0.0.9" {
		t.Fatalf("join request %+v", req)
	}
	if strings.Contains(body, "SWMTKN") {
		t.Fatalf("token in the answer: %s", body)
	}
	c, err := e.h.Clusters.Get(context.Background(), "c1")
	if err != nil {
		t.Fatal(err)
	}
	if clusters.HostOfNode(c)["n3"] != "a2" {
		t.Fatalf("members %+v", c.Members)
	}
	var details string
	if err := e.db.QueryRow(`SELECT details FROM audit_log WHERE action = 'cluster.node_join'`).Scan(&details); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(details, "SWMTKN") || !strings.Contains(details, `"node":"n3"`) || !strings.Contains(details, `"advertise_addr":"10.0.0.9"`) {
		t.Fatalf("audit %s", details)
	}
}

func TestJoinRefusals(t *testing.T) {
	cases := []struct {
		name   string
		setup  func(*joinHosts)
		req    joinRequest
		status int
		code   string
	}{
		{name: "closed port", setup: func(j *joinHosts) { j.closed["10.0.0.1"] = true }, req: joinRequest{HostID: "a2"}, status: http.StatusConflict, code: "swarm_join_refused"},
		{name: "host in the swarm", req: joinRequest{HostID: "a1"}, status: http.StatusConflict, code: "swarm_join_refused"},
		{name: "unknown host", req: joinRequest{HostID: "nope"}, status: http.StatusNotFound},
		{name: "bad advertise address", req: joinRequest{HostID: "a2", AdvertiseAddr: "10.0.0.1; reboot"}, status: http.StatusBadRequest, code: "invalid_advertise_addr"},
		{name: "advertise address needed",
			setup: func(j *joinHosts) {
				j.joinErr = errors.New("swarm write refused: " + agents.ErrAdvertiseAddr + ": could not choose an IP address to advertise")
			},
			req: joinRequest{HostID: "a2"}, status: http.StatusUnprocessableEntity, code: "swarm_join_advertise_addr"},
		{name: "join error quoting the token",
			setup: func(j *joinHosts) { j.joinErr = errors.New("rpc error: bad token " + joinTestToken) },
			req:   joinRequest{HostID: "a2"}, status: http.StatusBadGateway, code: "swarm_join_failed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, j := newJoinEnv(t)
			if tc.setup != nil {
				tc.setup(j)
			}
			code, _, body := e.join("root2", tc.req)
			if code != tc.status || tc.code != "" && !strings.Contains(body, `"code":"`+tc.code+`"`) {
				t.Fatalf("%d: %s", code, body)
			}
			if strings.Contains(body, "SWMTKN") {
				t.Fatalf("token in the answer: %s", body)
			}
			if tc.status != http.StatusUnprocessableEntity && tc.status != http.StatusBadGateway && (j.tokens != 0 || len(j.joins) != 0) {
				t.Fatalf("refused join read %d tokens, sent %d joins", j.tokens, len(j.joins))
			}
		})
	}
}

func TestJoinAsManagerIsNotReady(t *testing.T) {
	e, j := newJoinEnv(t)
	j.joinRole = "manager"
	code, out, body := e.join("root2", joinRequest{HostID: "a2"})
	if code != http.StatusOK || out.Ready || out.Role != "manager" {
		t.Fatalf("%d %+v: %s", code, out, body)
	}
}

func TestJoinNotReadyInTime(t *testing.T) {
	e, j := newJoinEnv(t)
	j.joinReady = false
	code, out, body := e.join("root2", joinRequest{HostID: "a2"})
	if code != http.StatusOK || out.Ready || out.Linked || out.State != "unknown" || out.NodeID != "n3" {
		t.Fatalf("%d %+v: %s", code, out, body)
	}
}

// clusters.nodes is global-only: a cluster or host scope never grants a
// join, whatever else it holds.
func TestJoinAccess(t *testing.T) {
	e, _ := newJoinEnv(t)
	c1 := rbac.Scope{Type: rbac.ScopeCluster, Host: "c1"}
	e.role("cluster-host-admin", []rbac.Perm{rbac.PermHostsView, rbac.PermHostsUpdate, rbac.PermClustersNodes}, c1)
	e.user("cadmin", "cluster-host-admin")
	e.role("host-limited", []rbac.Perm{rbac.PermClustersNodes, rbac.PermHostsUpdate})
	e.user("hostlimited", "host-limited")
	e.role("a2-admin", []rbac.Perm{rbac.PermHostsUpdate}, rbac.Scope{Type: rbac.ScopeHost, Host: "a2"})
	e.user("a2admin", "a2-admin")
	e.user("viewer1", "viewer")
	for _, u := range []string{"cadmin", "viewer1", "a2admin"} {
		if code, _, body := e.joinPreview(u, joinRequest{HostID: "a2"}); code != http.StatusForbidden {
			t.Fatalf("%s preview %d: %s", u, code, body)
		}
		if code, _, body := e.join(u, joinRequest{HostID: "a2"}); code != http.StatusForbidden {
			t.Fatalf("%s join %d: %s", u, code, body)
		}
	}
	if code, _, body := e.joinPreview("hostlimited", joinRequest{HostID: "a2"}); code != http.StatusOK {
		t.Fatalf("global clusters.nodes + hosts.update: %d %s", code, body)
	}
}

func TestJoinCandidates(t *testing.T) {
	e, j := newJoinEnv(t)
	j.old["a3"] = true
	rr := e.do(http.MethodGet, "/api/v1/clusters/c1/nodes/join/candidates", e.login("root2").AccessToken, nil)
	var list []joinCandidate
	if err := json.Unmarshal(rr.Body.Bytes(), &list); err != nil || rr.Code != http.StatusOK {
		t.Fatalf("%d %s", rr.Code, rr.Body)
	}
	got := map[string]string{}
	for _, c := range list {
		got[c.HostID] = c.Refused
	}
	want := map[string]string{"a2": "", "a3": joinRefuseAgentOld}
	if len(got) != len(want) || got["a2"] != want["a2"] || got["a3"] != want["a3"] {
		t.Fatalf("candidates %v", got)
	}
}
