package swarmwrite

import (
	"context"
	"errors"
	"testing"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"

	"github.com/dockmesh/dockmesh/internal/agents"
)

type nodeCli struct {
	manager bool
	node    swarm.Node
	updated []client.NodeUpdateOptions
	err     error
}

func (c *nodeCli) Info(context.Context, client.InfoOptions) (client.SystemInfoResult, error) {
	var r client.SystemInfoResult
	if c.manager {
		r.Info.Swarm.LocalNodeState = swarm.LocalNodeStateActive
		r.Info.Swarm.ControlAvailable = true
	}
	return r, nil
}

func (c *nodeCli) NodeInspect(_ context.Context, id string, _ client.NodeInspectOptions) (client.NodeInspectResult, error) {
	if id != c.node.ID {
		return client.NodeInspectResult{}, cerrdefs.ErrNotFound
	}
	return client.NodeInspectResult{Node: c.node}, nil
}

func (c *nodeCli) NodeUpdate(_ context.Context, _ string, o client.NodeUpdateOptions) (client.NodeUpdateResult, error) {
	if c.err != nil {
		return client.NodeUpdateResult{}, c.err
	}
	c.updated = append(c.updated, o)
	return client.NodeUpdateResult{}, nil
}

func labelledNode() swarm.Node {
	return swarm.Node{
		ID:          "n2",
		Meta:        swarm.Meta{Version: swarm.Version{Index: 42}},
		Spec:        swarm.NodeSpec{Annotations: swarm.Annotations{Name: "w1", Labels: map[string]string{"zone": "a"}}, Role: swarm.NodeRoleWorker, Availability: swarm.NodeAvailabilityActive},
		Description: swarm.NodeDescription{Hostname: "w1"},
	}
}

func TestNodeUpdateChangesOnlyAvailability(t *testing.T) {
	c := &nodeCli{manager: true, node: labelledNode()}
	res, err := NodeUpdate(context.Background(), c, agents.SwarmNodeUpdateReq{NodeID: "n2", From: "active", Availability: "drain"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Hostname != "w1" || len(c.updated) != 1 {
		t.Fatalf("res %+v updates %+v", res, c.updated)
	}
	u := c.updated[0]
	want := labelledNode().Spec
	want.Availability = swarm.NodeAvailabilityDrain
	if u.Version.Index != 42 || u.Spec.Availability != "drain" || u.Spec.Role != want.Role || u.Spec.Labels["zone"] != "a" || u.Spec.Name != "w1" {
		t.Fatalf("update %+v", u)
	}
}

func TestNodeUpdateRefusals(t *testing.T) {
	cases := []struct {
		name string
		cli  *nodeCli
		req  agents.SwarmNodeUpdateReq
		want error
	}{
		{"not a manager", &nodeCli{node: labelledNode()}, agents.SwarmNodeUpdateReq{NodeID: "n2", From: "active", Availability: "drain"}, agents.ErrNotSwarmManager},
		{"unknown node", &nodeCli{manager: true, node: labelledNode()}, agents.SwarmNodeUpdateReq{NodeID: "n9", From: "active", Availability: "drain"}, agents.ErrSwarmWriteRefused},
		{"changed meanwhile", &nodeCli{manager: true, node: labelledNode()}, agents.SwarmNodeUpdateReq{NodeID: "n2", From: "pause", Availability: "drain"}, agents.ErrSwarmWriteRefused},
		{"same availability", &nodeCli{manager: true, node: labelledNode()}, agents.SwarmNodeUpdateReq{NodeID: "n2", From: "active", Availability: "active"}, agents.ErrSwarmWriteRefused},
		{"unknown availability", &nodeCli{manager: true, node: labelledNode()}, agents.SwarmNodeUpdateReq{NodeID: "n2", From: "active", Availability: "off"}, agents.ErrSwarmWriteRefused},
		{"bad node id", &nodeCli{manager: true, node: labelledNode()}, agents.SwarmNodeUpdateReq{NodeID: "../x", From: "active", Availability: "drain"}, agents.ErrSwarmWriteRefused},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NodeUpdate(context.Background(), tc.cli, tc.req)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err %v, want %v", err, tc.want)
			}
			if len(tc.cli.updated) != 0 {
				t.Fatalf("updated %+v", tc.cli.updated)
			}
		})
	}
}

// A version conflict from dockerd comes back as an error, never retried
// with a newer version.
func TestNodeUpdateVersionConflict(t *testing.T) {
	c := &nodeCli{manager: true, node: labelledNode(), err: errors.New("update out of sequence")}
	if _, err := NodeUpdate(context.Background(), c, agents.SwarmNodeUpdateReq{NodeID: "n2", From: "active", Availability: "pause"}); err == nil {
		t.Fatal("conflict accepted")
	}
}
