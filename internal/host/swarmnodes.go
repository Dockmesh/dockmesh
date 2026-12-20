package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/swarmwrite"
)

// ErrAgentNoSwarmNodes: the agent predates the Swarm node list.
var ErrAgentNoSwarmNodes = errors.New("the agent is too old to list Swarm nodes; upgrade it")

// SwarmNodes lists the Swarm's nodes as the local daemon sees them; it
// fails unless the daemon is a manager.
func (h *LocalHost) SwarmNodes(ctx context.Context) ([]agents.SwarmNode, error) {
	l, err := h.SwarmNodeList(ctx)
	return l.Nodes, err
}

// SwarmNodes asks the agent's daemon for the Swarm's nodes; it fails
// unless that daemon is a manager.
func (h *RemoteHost) SwarmNodes(ctx context.Context) ([]agents.SwarmNode, error) {
	l, err := h.SwarmNodeList(ctx)
	return l.Nodes, err
}

// SwarmNodes lists the Swarm's nodes through host id.
func (r *Registry) SwarmNodes(ctx context.Context, id string) ([]agents.SwarmNode, error) {
	l, err := r.SwarmNodeList(ctx, id)
	return l.Nodes, err
}

// ErrAgentNoSwarmNodesWrite: the agent predates the node availability
// frames.
var ErrAgentNoSwarmNodesWrite = errors.New("the manager agent is too old to change node availability; update it")

type swarmNodeWriter interface {
	swarmPlacement(ctx context.Context) (agents.SwarmPlacementResp, error)
	swarmNodeUpdate(ctx context.Context, req agents.SwarmNodeUpdateReq) (agents.SwarmNodeUpdateResp, error)
}

func (r *Registry) nodeWriter(id string) (swarmNodeWriter, error) {
	h, err := r.Pick(id)
	if err != nil {
		return nil, err
	}
	w, ok := h.(swarmNodeWriter)
	if !ok {
		return nil, ErrUnknownHost
	}
	return w, nil
}

// SwarmPlacement reads nodes, services and the tasks meant to run through
// manager host id, for a drain preview.
func (r *Registry) SwarmPlacement(ctx context.Context, id string) (agents.SwarmPlacementResp, error) {
	w, err := r.nodeWriter(id)
	if err != nil {
		return agents.SwarmPlacementResp{}, err
	}
	return w.swarmPlacement(ctx)
}

// SwarmNodeUpdate sets a node's availability through manager host id.
func (r *Registry) SwarmNodeUpdate(ctx context.Context, id string, req agents.SwarmNodeUpdateReq) (agents.SwarmNodeUpdateResp, error) {
	if err := req.Validate(); err != nil {
		return agents.SwarmNodeUpdateResp{}, err
	}
	w, err := r.nodeWriter(id)
	if err != nil {
		return agents.SwarmNodeUpdateResp{}, err
	}
	return w.swarmNodeUpdate(ctx, req)
}

func (h *RemoteHost) swarmPlacement(ctx context.Context) (agents.SwarmPlacementResp, error) {
	var out agents.SwarmPlacementResp
	ag, err := h.live()
	if err != nil {
		return out, err
	}
	if !ag.Hello.Has(agents.CapSwarmNodesWrite) {
		return out, ErrAgentNoSwarmNodesWrite
	}
	data, err := h.request(ctx, agents.FrameReqSwarmPlacement, nil)
	if err != nil {
		return out, agentAnswerError(err)
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return out, fmt.Errorf("decode %s: %w", agents.FrameReqSwarmPlacement, err)
	}
	return agents.SanitizeSwarmPlacement(out), nil
}

func (h *RemoteHost) swarmNodeUpdate(ctx context.Context, req agents.SwarmNodeUpdateReq) (agents.SwarmNodeUpdateResp, error) {
	var out agents.SwarmNodeUpdateResp
	err := h.swarmFrame(ctx, agents.CapSwarmNodesWrite, ErrAgentNoSwarmNodesWrite, agents.FrameReqSwarmNodeUpdate, req, &out)
	return out, err
}

func (h *LocalHost) swarmPlacement(ctx context.Context) (agents.SwarmPlacementResp, error) {
	var out agents.SwarmPlacementResp
	data, err := h.swarmRead(ctx, agents.FrameReqSwarmPlacement, nil)
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return out, fmt.Errorf("decode %s: %w", agents.FrameReqSwarmPlacement, err)
	}
	return out, nil
}

func (h *LocalHost) swarmNodeUpdate(ctx context.Context, req agents.SwarmNodeUpdateReq) (agents.SwarmNodeUpdateResp, error) {
	if h.cli == nil || !h.cli.Connected() {
		return agents.SwarmNodeUpdateResp{}, ErrNoDocker
	}
	return swarmwrite.NodeUpdate(ctx, h.cli.Raw(), req)
}
