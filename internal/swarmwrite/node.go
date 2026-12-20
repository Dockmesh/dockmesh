package swarmwrite

import (
	"context"
	"fmt"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"

	"github.com/dockmesh/dockmesh/internal/agents"
)

// NodeAPI is the part of the Docker client a node update uses.
type NodeAPI interface {
	infoAPI
	NodeInspect(ctx context.Context, nodeID string, options client.NodeInspectOptions) (client.NodeInspectResult, error)
	NodeUpdate(ctx context.Context, nodeID string, options client.NodeUpdateOptions) (client.NodeUpdateResult, error)
}

// nodeTimeout is below the server's wait for req.swarm.node.update.
const nodeTimeout = 45 * time.Second

// NodeUpdate sets one node's availability and changes nothing else of its
// spec. The update carries the version just read, so a change made in
// between fails instead of being overwritten; a node whose availability
// is no longer req.From is refused, since the server's preview was made
// for that one.
func NodeUpdate(ctx context.Context, cli NodeAPI, req agents.SwarmNodeUpdateReq) (agents.SwarmNodeUpdateResp, error) {
	ctx, cancel := context.WithTimeout(ctx, nodeTimeout)
	defer cancel()
	if err := req.Validate(); err != nil {
		return agents.SwarmNodeUpdateResp{}, err
	}
	if err := requireManager(ctx, cli); err != nil {
		return agents.SwarmNodeUpdateResp{}, err
	}
	res, err := cli.NodeInspect(ctx, req.NodeID, client.NodeInspectOptions{})
	if cerrdefs.IsNotFound(err) {
		return agents.SwarmNodeUpdateResp{}, fmt.Errorf("%w: node %s is not in the Swarm", agents.ErrSwarmWriteRefused, req.NodeID)
	}
	if err != nil {
		return agents.SwarmNodeUpdateResp{}, fmt.Errorf("inspect node: %w", err)
	}
	n := res.Node
	if n.ID != req.NodeID {
		return agents.SwarmNodeUpdateResp{}, fmt.Errorf("%w: node %s is not in the Swarm", agents.ErrSwarmWriteRefused, req.NodeID)
	}
	out := agents.SwarmNodeUpdateResp{NodeID: n.ID, Hostname: n.Description.Hostname}
	if cur := string(n.Spec.Availability); cur != req.From {
		return out, fmt.Errorf("%w: node %s is %s by now, not %s; preview again", agents.ErrSwarmWriteRefused, n.Description.Hostname, cur, req.From)
	}
	spec := n.Spec
	spec.Availability = swarm.NodeAvailability(req.Availability)
	if _, err := cli.NodeUpdate(ctx, n.ID, client.NodeUpdateOptions{Version: n.Version, Spec: spec}); err != nil {
		return out, fmt.Errorf("update node: %w", err)
	}
	return out, nil
}
