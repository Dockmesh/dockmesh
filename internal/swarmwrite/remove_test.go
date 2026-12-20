package swarmwrite

import (
	"context"
	"errors"
	"strings"
	"testing"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"

	"github.com/dockmesh/dockmesh/internal/agents"
)

type leaveCli struct {
	state   swarm.LocalNodeState
	manager bool
	nodeID  string
	err     error
	leaves  []client.SwarmLeaveOptions
}

func (c *leaveCli) Info(context.Context, client.InfoOptions) (client.SystemInfoResult, error) {
	var r client.SystemInfoResult
	r.Info.Swarm.LocalNodeState = c.state
	r.Info.Swarm.ControlAvailable = c.manager
	r.Info.Swarm.NodeID = c.nodeID
	return r, nil
}

func (c *leaveCli) SwarmLeave(_ context.Context, o client.SwarmLeaveOptions) (client.SwarmLeaveResult, error) {
	c.leaves = append(c.leaves, o)
	if c.err != nil {
		return client.SwarmLeaveResult{}, c.err
	}
	c.state, c.nodeID = swarm.LocalNodeStateInactive, ""
	return client.SwarmLeaveResult{}, nil
}

func TestLeave(t *testing.T) {
	cases := []struct {
		name       string
		cli        *leaveCli
		node       string
		wantErr    string
		wantLeaves int
		already    bool
	}{
		{name: "worker leaves", cli: &leaveCli{state: swarm.LocalNodeStateActive, nodeID: "n2"}, node: "n2", wantLeaves: 1},
		{name: "manager is refused", cli: &leaveCli{state: swarm.LocalNodeStateActive, manager: true, nodeID: "n2"}, node: "n2", wantErr: "is a manager"},
		{name: "other node is refused", cli: &leaveCli{state: swarm.LocalNodeStateActive, nodeID: "n9"}, node: "n2", wantErr: "is node n9, not n2"},
		{name: "host outside a swarm left already", cli: &leaveCli{state: swarm.LocalNodeStateInactive}, node: "n2", already: true},
		{name: "invalid node id never reaches the daemon", cli: &leaveCli{state: swarm.LocalNodeStateActive, nodeID: "n2"}, node: "N2;", wantErr: "invalid node id"},
		{name: "daemon error", cli: &leaveCli{state: swarm.LocalNodeStateActive, nodeID: "n2", err: errors.New("context deadline exceeded")}, node: "n2", wantErr: "leave swarm", wantLeaves: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := Leave(context.Background(), tc.cli, agents.SwarmLeaveReq{NodeID: tc.node})
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err %v, want %q", err, tc.wantErr)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if len(tc.cli.leaves) != tc.wantLeaves {
				t.Fatalf("%d leaves, want %d", len(tc.cli.leaves), tc.wantLeaves)
			}
			for _, l := range tc.cli.leaves {
				if l.Force {
					t.Error("leave with force")
				}
			}
			if res.AlreadyLeft != tc.already {
				t.Errorf("already left %v", res.AlreadyLeft)
			}
			if err == nil && res.NodeState != string(swarm.LocalNodeStateInactive) {
				t.Errorf("state %q after the leave", res.NodeState)
			}
		})
	}
}

type removeCli struct {
	manager bool
	node    swarm.Node
	removed []string
	forced  bool
}

func (c *removeCli) Info(context.Context, client.InfoOptions) (client.SystemInfoResult, error) {
	var r client.SystemInfoResult
	if c.manager {
		r.Info.Swarm.LocalNodeState = swarm.LocalNodeStateActive
		r.Info.Swarm.ControlAvailable = true
	}
	return r, nil
}

func (c *removeCli) NodeInspect(_ context.Context, id string, _ client.NodeInspectOptions) (client.NodeInspectResult, error) {
	if id != c.node.ID {
		return client.NodeInspectResult{}, cerrdefs.ErrNotFound
	}
	return client.NodeInspectResult{Node: c.node}, nil
}

func (c *removeCli) NodeRemove(_ context.Context, id string, o client.NodeRemoveOptions) (client.NodeRemoveResult, error) {
	c.removed = append(c.removed, id)
	c.forced = c.forced || o.Force
	return client.NodeRemoveResult{}, nil
}

func workerNode(state swarm.NodeState) swarm.Node {
	return swarm.Node{
		ID:          "n2",
		Spec:        swarm.NodeSpec{Role: swarm.NodeRoleWorker, Availability: swarm.NodeAvailabilityDrain},
		Description: swarm.NodeDescription{Hostname: "w1"},
		Status:      swarm.NodeStatus{State: state},
	}
}

func TestNodeRemove(t *testing.T) {
	manager := workerNode(swarm.NodeStateDown)
	manager.Spec.Role = swarm.NodeRoleManager
	manager.ManagerStatus = &swarm.ManagerStatus{Reachability: swarm.ReachabilityUnreachable}
	cases := []struct {
		name    string
		cli     *removeCli
		node    string
		wantErr string
		removed bool
		absent  bool
	}{
		{name: "down worker is removed", cli: &removeCli{manager: true, node: workerNode(swarm.NodeStateDown)}, node: "n2", removed: true},
		{name: "ready worker is refused", cli: &removeCli{manager: true, node: workerNode(swarm.NodeStateReady)}, node: "n2", wantErr: "only a node that is down"},
		{name: "manager is refused", cli: &removeCli{manager: true, node: manager}, node: "n2", wantErr: "is a manager"},
		{name: "not on a manager", cli: &removeCli{node: workerNode(swarm.NodeStateDown)}, node: "n2", wantErr: agents.ErrNotSwarmManager.Error()},
		{name: "node gone is no error", cli: &removeCli{manager: true, node: workerNode(swarm.NodeStateDown)}, node: "n7", absent: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := NodeRemove(context.Background(), tc.cli, agents.SwarmNodeRemoveReq{NodeID: tc.node})
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err %v, want %q", err, tc.wantErr)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if got := len(tc.cli.removed) > 0; got != tc.removed {
				t.Fatalf("removed %v, want %v", tc.cli.removed, tc.removed)
			}
			if tc.cli.forced {
				t.Error("remove with force")
			}
			if res.Absent != tc.absent {
				t.Errorf("absent %v", res.Absent)
			}
		})
	}
}

type rotateCli struct {
	manager bool
	sw      swarm.Swarm
	updates []client.SwarmUpdateOptions
	noop    bool
}

func (c *rotateCli) Info(context.Context, client.InfoOptions) (client.SystemInfoResult, error) {
	var r client.SystemInfoResult
	if c.manager {
		r.Info.Swarm.LocalNodeState = swarm.LocalNodeStateActive
		r.Info.Swarm.ControlAvailable = true
	}
	return r, nil
}

func (c *rotateCli) SwarmInspect(context.Context, client.SwarmInspectOptions) (client.SwarmInspectResult, error) {
	return client.SwarmInspectResult{Swarm: c.sw}, nil
}

func (c *rotateCli) SwarmUpdate(_ context.Context, o client.SwarmUpdateOptions) (client.SwarmUpdateResult, error) {
	c.updates = append(c.updates, o)
	if !c.noop {
		c.sw.JoinTokens = swarm.JoinTokens{Worker: testToken + "w", Manager: testToken + "m"}
	}
	return client.SwarmUpdateResult{}, nil
}

func TestRotateJoinTokens(t *testing.T) {
	sw := swarm.Swarm{
		ClusterInfo: swarm.ClusterInfo{Meta: swarm.Meta{Version: swarm.Version{Index: 7}}, Spec: swarm.Spec{Annotations: swarm.Annotations{Name: "default"}}},
		JoinTokens:  swarm.JoinTokens{Worker: testToken, Manager: testToken + "x"},
	}
	cli := &rotateCli{manager: true, sw: sw}
	res, err := RotateJoinTokens(context.Background(), cli)
	if err != nil || !res.Rotated {
		t.Fatalf("rotated %v, err %v", res.Rotated, err)
	}
	u := cli.updates[0]
	if !u.RotateWorkerToken || !u.RotateManagerToken || u.RotateManagerUnlockKey {
		t.Errorf("rotate flags %+v", u)
	}
	if u.Version.Index != 7 || u.Spec.Name != "default" {
		t.Errorf("update did not carry the read version and spec: %+v", u)
	}

	if _, err := RotateJoinTokens(context.Background(), &rotateCli{manager: true, sw: sw, noop: true}); err == nil {
		t.Error("unchanged tokens reported as rotated")
	}
	if _, err := RotateJoinTokens(context.Background(), &rotateCli{sw: sw}); !errors.Is(err, agents.ErrNotSwarmManager) {
		t.Errorf("worker: %v", err)
	}
}
