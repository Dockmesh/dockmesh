package swarmwrite

import (
	"context"
	"errors"
	"fmt"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"

	"github.com/dockmesh/dockmesh/internal/agents"
)

// LeaveAPI is the part of the Docker client a leave uses.
type LeaveAPI interface {
	infoAPI
	SwarmLeave(ctx context.Context, options client.SwarmLeaveOptions) (client.SwarmLeaveResult, error)
}

// NodeRemoveAPI is the part of the Docker client a node remove uses.
type NodeRemoveAPI interface {
	infoAPI
	NodeInspect(ctx context.Context, nodeID string, options client.NodeInspectOptions) (client.NodeInspectResult, error)
	NodeRemove(ctx context.Context, nodeID string, options client.NodeRemoveOptions) (client.NodeRemoveResult, error)
}

// RotateAPI is the part of the Docker client a join token rotation uses.
type RotateAPI interface {
	infoAPI
	SwarmInspect(ctx context.Context, options client.SwarmInspectOptions) (client.SwarmInspectResult, error)
	SwarmUpdate(ctx context.Context, options client.SwarmUpdateOptions) (client.SwarmUpdateResult, error)
}

// Leave takes this host out of its Swarm, never with force. A manager is
// refused: its leave would change the Raft quorum. So is a host that is
// another node than req.NodeID.
func Leave(ctx context.Context, cli LeaveAPI, req agents.SwarmLeaveReq) (agents.SwarmLeaveResp, error) {
	ctx, cancel := context.WithTimeout(ctx, nodeTimeout)
	defer cancel()
	if err := req.Validate(); err != nil {
		return agents.SwarmLeaveResp{}, err
	}
	info, err := cli.Info(ctx, client.InfoOptions{})
	if err != nil {
		return agents.SwarmLeaveResp{}, fmt.Errorf("read swarm state: %w", err)
	}
	sw := info.Info.Swarm
	if sw.LocalNodeState == swarm.LocalNodeStateInactive {
		return agents.SwarmLeaveResp{}, fmt.Errorf("%w: this host is in no Swarm, so its link to node %s is stale; remove the node once it is down", agents.ErrSwarmWriteRefused, req.NodeID)
	}
	if sw.ControlAvailable {
		return agents.SwarmLeaveResp{}, fmt.Errorf("%w: this host is a manager; managers never leave through Dockmesh", agents.ErrSwarmWriteRefused)
	}
	if sw.NodeID != req.NodeID {
		return agents.SwarmLeaveResp{}, fmt.Errorf("%w: this host is node %s, not %s", agents.ErrSwarmWriteRefused, sw.NodeID, req.NodeID)
	}
	if _, err := cli.SwarmLeave(ctx, client.SwarmLeaveOptions{Force: false}); err != nil {
		return agents.SwarmLeaveResp{}, fmt.Errorf("leave swarm: %w", err)
	}
	after, err := cli.Info(context.WithoutCancel(ctx), client.InfoOptions{})
	if err != nil {
		return agents.SwarmLeaveResp{}, fmt.Errorf("read swarm state after the leave: %w", err)
	}
	return agents.SwarmLeaveResp{NodeState: string(after.Info.Swarm.LocalNodeState)}, nil
}

// NodeRemove removes a worker from the node list on a manager, never with
// force: only a node Swarm reports as down, which has left or is gone.
func NodeRemove(ctx context.Context, cli NodeRemoveAPI, req agents.SwarmNodeRemoveReq) (agents.SwarmNodeRemoveResp, error) {
	ctx, cancel := context.WithTimeout(ctx, nodeTimeout)
	defer cancel()
	if err := req.Validate(); err != nil {
		return agents.SwarmNodeRemoveResp{}, err
	}
	if err := requireManager(ctx, cli); err != nil {
		return agents.SwarmNodeRemoveResp{}, err
	}
	res, err := cli.NodeInspect(ctx, req.NodeID, client.NodeInspectOptions{})
	if cerrdefs.IsNotFound(err) {
		return agents.SwarmNodeRemoveResp{NodeID: req.NodeID, Absent: true}, nil
	}
	if err != nil {
		return agents.SwarmNodeRemoveResp{}, fmt.Errorf("inspect node: %w", err)
	}
	n := res.Node
	if n.ID != req.NodeID {
		return agents.SwarmNodeRemoveResp{NodeID: req.NodeID, Absent: true}, nil
	}
	out := agents.SwarmNodeRemoveResp{NodeID: n.ID, Hostname: n.Description.Hostname}
	if n.Spec.Role == swarm.NodeRoleManager || n.ManagerStatus != nil {
		return out, fmt.Errorf("%w: node %s is a manager; demote it first", agents.ErrSwarmWriteRefused, n.Description.Hostname)
	}
	if n.Status.State != swarm.NodeStateDown {
		return out, fmt.Errorf("%w: node %s is %s; only a node that is down can be removed", agents.ErrSwarmWriteRefused, n.Description.Hostname, n.Status.State)
	}
	if _, err := cli.NodeRemove(ctx, n.ID, client.NodeRemoveOptions{Force: false}); err != nil {
		return out, fmt.Errorf("remove node: %w", err)
	}
	return out, nil
}

// RotateJoinTokens replaces the worker and the manager join token, so a
// token that got out no longer joins. Nodes already in the Swarm are not
// affected. The tokens are compared here and never returned.
func RotateJoinTokens(ctx context.Context, cli RotateAPI) (agents.SwarmJoinRotateResp, error) {
	ctx, cancel := context.WithTimeout(ctx, nodeTimeout)
	defer cancel()
	if err := requireManager(ctx, cli); err != nil {
		return agents.SwarmJoinRotateResp{}, err
	}
	before, err := cli.SwarmInspect(ctx, client.SwarmInspectOptions{})
	if err != nil {
		return agents.SwarmJoinRotateResp{}, fmt.Errorf("inspect swarm: %s", agents.ScrubJoinToken(err.Error()))
	}
	_, err = cli.SwarmUpdate(ctx, client.SwarmUpdateOptions{
		Version:            before.Swarm.Version,
		Spec:               before.Swarm.Spec,
		RotateWorkerToken:  true,
		RotateManagerToken: true,
	})
	if err != nil {
		return agents.SwarmJoinRotateResp{}, fmt.Errorf("rotate join tokens: %s", agents.ScrubJoinToken(err.Error()))
	}
	after, err := cli.SwarmInspect(ctx, client.SwarmInspectOptions{})
	if err != nil {
		return agents.SwarmJoinRotateResp{}, fmt.Errorf("inspect swarm after the rotation: %s", agents.ScrubJoinToken(err.Error()))
	}
	old, cur := before.Swarm.JoinTokens, after.Swarm.JoinTokens
	rotated := cur.Worker != "" && cur.Manager != "" && cur.Worker != old.Worker && cur.Manager != old.Manager
	if !rotated {
		return agents.SwarmJoinRotateResp{}, errors.New("the manager still reports the old join tokens")
	}
	return agents.SwarmJoinRotateResp{Rotated: true}, nil
}
