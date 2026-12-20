package swarmwrite

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"

	"github.com/dockmesh/dockmesh/internal/agents"
)

const testToken = "SWMTKN-1-3pu6hszjas19xyp7ghgosyx9k8atbfcr8p2is99znpy26u2lkl-1awxwuwd3z9j1z3puu7rcgdbx"

type joinCli struct {
	state   swarm.LocalNodeState
	manager bool
	os      string
	joinErr error
	joins   []client.SwarmJoinOptions
	tokens  swarm.JoinTokens
}

func (c *joinCli) Info(context.Context, client.InfoOptions) (client.SystemInfoResult, error) {
	var r client.SystemInfoResult
	r.Info.OSType = c.os
	r.Info.Swarm.LocalNodeState = c.state
	r.Info.Swarm.ControlAvailable = c.manager
	if c.state == swarm.LocalNodeStateActive {
		r.Info.Swarm.NodeID = "newnode1"
	}
	return r, nil
}

func (c *joinCli) SwarmJoin(_ context.Context, o client.SwarmJoinOptions) (client.SwarmJoinResult, error) {
	c.joins = append(c.joins, o)
	if c.joinErr != nil {
		return client.SwarmJoinResult{}, c.joinErr
	}
	c.state = swarm.LocalNodeStateActive
	return client.SwarmJoinResult{}, nil
}

func (c *joinCli) SwarmInspect(context.Context, client.SwarmInspectOptions) (client.SwarmInspectResult, error) {
	var r client.SwarmInspectResult
	r.Swarm.JoinTokens = c.tokens
	return r, nil
}

func joinReq() agents.SwarmJoinReq {
	return agents.SwarmJoinReq{Token: testToken, RemoteAddrs: []string{"10.0.0.1:2377"}}
}

func TestJoin(t *testing.T) {
	cases := []struct {
		name      string
		cli       *joinCli
		req       agents.SwarmJoinReq
		wantErr   string
		wantJoins int
		pending   bool
	}{
		{name: "inactive linux host joins", cli: &joinCli{state: swarm.LocalNodeStateInactive, os: "linux"}, req: joinReq(), wantJoins: 1},
		{name: "host in a swarm is refused", cli: &joinCli{state: swarm.LocalNodeStateActive, os: "linux"}, req: joinReq(), wantErr: "not outside a Swarm"},
		{name: "pending host is refused", cli: &joinCli{state: swarm.LocalNodeStatePending, os: "linux"}, req: joinReq(), wantErr: "not outside a Swarm"},
		{name: "windows host is refused", cli: &joinCli{state: swarm.LocalNodeStateInactive, os: "windows"}, req: joinReq(), wantErr: "only Linux"},
		{name: "bad token never reaches the daemon", cli: &joinCli{state: swarm.LocalNodeStateInactive, os: "linux"},
			req: agents.SwarmJoinReq{Token: "SWMTKN-2-x", RemoteAddrs: []string{"10.0.0.1:2377"}}, wantErr: "not a Swarm join token"},
		{name: "host name as remote is refused", cli: &joinCli{state: swarm.LocalNodeStateInactive, os: "linux"},
			req: agents.SwarmJoinReq{Token: testToken, RemoteAddrs: []string{"m1:2377"}}, wantErr: "not an IP address"},
		{name: "advertise address error names the code",
			cli: &joinCli{state: swarm.LocalNodeStateInactive, os: "linux", joinErr: errors.New("could not choose an IP address to advertise since this system has multiple addresses on different interfaces")},
			req: joinReq(), wantErr: agents.ErrAdvertiseAddr, wantJoins: 1},
		{name: "dockerd timeout is a pending join",
			cli: &joinCli{state: swarm.LocalNodeStateInactive, os: "linux", joinErr: errors.New("Timeout was reached before node joined. The attempt to join the swarm will continue in the background. Use the \"docker info\" command to see the current swarm status of your node.")},
			req: joinReq(), wantJoins: 1, pending: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := Join(context.Background(), tc.cli, tc.req)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err %v, want %q", err, tc.wantErr)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if len(tc.cli.joins) != tc.wantJoins {
				t.Fatalf("%d joins, want %d", len(tc.cli.joins), tc.wantJoins)
			}
			if tc.wantJoins == 1 {
				o := tc.cli.joins[0]
				if o.JoinToken != testToken || o.ListenAddr != "0.0.0.0:2377" || len(o.RemoteAddrs) != 1 || o.Availability != "" {
					t.Fatalf("join options %+v", o)
				}
			}
			if res.Pending != tc.pending {
				t.Fatalf("pending %v", res.Pending)
			}
			if tc.wantErr == "" && !tc.pending && (res.NodeID != "newnode1" || res.NodeState != "active") {
				t.Fatalf("result %+v", res)
			}
		})
	}
}

// A daemon error that quotes the token must not carry it on.
func TestJoinErrorDropsTheToken(t *testing.T) {
	c := &joinCli{state: swarm.LocalNodeStateInactive, os: "linux", joinErr: errors.New("rpc error: invalid join token " + testToken)}
	_, err := Join(context.Background(), c, joinReq())
	if err == nil || strings.Contains(err.Error(), "SWMTKN") || !strings.Contains(err.Error(), "[join token]") {
		t.Fatalf("err %v", err)
	}
}

// A manager token makes the host a manager; the agent reports that
// instead of a normal join.
func TestJoinAsManagerIsReported(t *testing.T) {
	c := &managerJoinCli{joinCli{state: swarm.LocalNodeStateInactive, os: "linux"}}
	_, err := Join(context.Background(), c, joinReq())
	if !errors.Is(err, agents.ErrSwarmWriteRefused) || !strings.Contains(err.Error(), "manager") {
		t.Fatalf("err %v", err)
	}
}

type managerJoinCli struct{ joinCli }

func (c *managerJoinCli) Info(ctx context.Context, o client.InfoOptions) (client.SystemInfoResult, error) {
	r, err := c.joinCli.Info(ctx, o)
	r.Info.Swarm.ControlAvailable = c.state == swarm.LocalNodeStateActive
	return r, err
}

func TestJoinToken(t *testing.T) {
	c := &joinCli{state: swarm.LocalNodeStateActive, manager: true, tokens: swarm.JoinTokens{Worker: testToken, Manager: "SWMTKN-1-aaa-bbb"}}
	res, err := JoinToken(context.Background(), c)
	if err != nil || res.Token != testToken {
		t.Fatalf("%+v %v", res, err)
	}
	if _, err := JoinToken(context.Background(), &joinCli{state: swarm.LocalNodeStateActive, tokens: c.tokens}); !errors.Is(err, agents.ErrNotSwarmManager) {
		t.Fatalf("worker answered: %v", err)
	}
	if _, err := JoinToken(context.Background(), &joinCli{state: swarm.LocalNodeStateActive, manager: true}); err == nil {
		t.Fatal("empty token accepted")
	}
}

type fakeConn struct{ net.Conn }

func (fakeConn) Close() error { return nil }

func TestProbe(t *testing.T) {
	old := probeDial
	t.Cleanup(func() { probeDial = old })
	var (
		mu     sync.Mutex
		dialed []string
	)
	probeDial = func(_ context.Context, addr string) (net.Conn, error) {
		mu.Lock()
		dialed = append(dialed, addr)
		mu.Unlock()
		switch addr {
		case "10.0.0.1:2377":
			return fakeConn{}, nil
		case "10.0.0.1:7946":
			return nil, &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}
		case "[fd00::2]:2377":
			return nil, &net.OpError{Op: "dial", Err: syscall.EHOSTUNREACH}
		}
		return nil, context.DeadlineExceeded
	}
	res, err := Probe(context.Background(), agents.NetProbeReq{Targets: []agents.NetProbeTarget{
		{Addr: "10.0.0.1", Port: 2377}, {Addr: "10.0.0.1", Port: 7946}, {Addr: "fd00::2", Port: 2377}, {Addr: "10.0.0.3", Port: 7946},
	}})
	if err != nil {
		t.Fatal(err)
	}
	want := []agents.NetProbeResult{
		{Addr: "10.0.0.1", Port: 2377, OK: true},
		{Addr: "10.0.0.1", Port: 7946, Error: agents.ProbeErrRefused},
		{Addr: "fd00::2", Port: 2377, Error: agents.ProbeErrUnreachable},
		{Addr: "10.0.0.3", Port: 7946, Error: agents.ProbeErrTimeout},
	}
	for i, w := range want {
		if res.Results[i] != w {
			t.Fatalf("result %d = %+v, want %+v", i, res.Results[i], w)
		}
	}
	dialed = nil
	for _, bad := range []agents.NetProbeReq{
		{},
		{Targets: []agents.NetProbeTarget{{Addr: "10.0.0.1", Port: 22}}},
		{Targets: []agents.NetProbeTarget{{Addr: "example.com", Port: 2377}}},
		{Targets: []agents.NetProbeTarget{{Addr: "0.0.0.0", Port: 2377}}},
		{Targets: make([]agents.NetProbeTarget, agents.MaxProbeTargets+1)},
	} {
		if _, err := Probe(context.Background(), bad); !errors.Is(err, agents.ErrSwarmWriteRefused) {
			t.Fatalf("%+v accepted: %v", bad, err)
		}
	}
	if len(dialed) != 0 {
		t.Fatalf("refused probes dialed %v", dialed)
	}
}
