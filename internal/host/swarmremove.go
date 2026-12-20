package host

import (
	"context"
	"errors"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/swarmwrite"
)

var (
	// ErrAgentNoSwarmNodeRemove: the agent predates the leave and node
	// remove frames.
	ErrAgentNoSwarmNodeRemove = errors.New("the agent is too old to take a node out of a Swarm through Dockmesh; update it")
	// ErrAgentNoJoinRotate: the agent predates the join token rotation.
	ErrAgentNoJoinRotate = errors.New("the manager agent is too old to rotate the join tokens; update it")
)

type swarmRemover interface {
	removeSupport() error
	swarmLeave(ctx context.Context, req agents.SwarmLeaveReq) (agents.SwarmLeaveResp, error)
	swarmNodeRemove(ctx context.Context, req agents.SwarmNodeRemoveReq) (agents.SwarmNodeRemoveResp, error)
	swarmJoinRotate(ctx context.Context) (agents.SwarmJoinRotateResp, error)
}

func (r *Registry) remover(id string) (swarmRemover, error) {
	h, err := r.Pick(id)
	if err != nil {
		return nil, err
	}
	rm, ok := h.(swarmRemover)
	if !ok {
		return nil, ErrUnknownHost
	}
	return rm, nil
}

// SwarmRemoveSupport is nil when host id can leave a Swarm or remove a
// node through Dockmesh: the local host, or an online agent with the
// frames.
func (r *Registry) SwarmRemoveSupport(id string) error {
	rm, err := r.remover(id)
	if err != nil {
		return err
	}
	return rm.removeSupport()
}

// SwarmLeave makes worker host id leave its Swarm.
func (r *Registry) SwarmLeave(ctx context.Context, id string, req agents.SwarmLeaveReq) (agents.SwarmLeaveResp, error) {
	if err := req.Validate(); err != nil {
		return agents.SwarmLeaveResp{}, err
	}
	rm, err := r.remover(id)
	if err != nil {
		return agents.SwarmLeaveResp{}, err
	}
	resp, err := rm.swarmLeave(ctx, req)
	resp.NodeState = agents.SanitizeNodeState(resp.NodeState)
	return resp, err
}

// SwarmNodeRemove removes a down worker through manager host id.
func (r *Registry) SwarmNodeRemove(ctx context.Context, id string, req agents.SwarmNodeRemoveReq) (agents.SwarmNodeRemoveResp, error) {
	if err := req.Validate(); err != nil {
		return agents.SwarmNodeRemoveResp{}, err
	}
	rm, err := r.remover(id)
	if err != nil {
		return agents.SwarmNodeRemoveResp{}, err
	}
	return rm.swarmNodeRemove(ctx, req)
}

// SwarmJoinRotate rotates both join tokens through manager host id.
func (r *Registry) SwarmJoinRotate(ctx context.Context, id string) (agents.SwarmJoinRotateResp, error) {
	rm, err := r.remover(id)
	if err != nil {
		return agents.SwarmJoinRotateResp{}, err
	}
	return rm.swarmJoinRotate(ctx)
}

func (h *RemoteHost) removeSupport() error {
	ag, err := h.live()
	if err != nil {
		return err
	}
	if !ag.Hello.Has(agents.CapSwarmNodeRemove) {
		return ErrAgentNoSwarmNodeRemove
	}
	return nil
}

func (h *RemoteHost) swarmLeave(ctx context.Context, req agents.SwarmLeaveReq) (agents.SwarmLeaveResp, error) {
	var out agents.SwarmLeaveResp
	err := h.swarmFrame(ctx, agents.CapSwarmNodeRemove, ErrAgentNoSwarmNodeRemove, agents.FrameReqSwarmLeave, req, &out)
	return out, err
}

func (h *RemoteHost) swarmNodeRemove(ctx context.Context, req agents.SwarmNodeRemoveReq) (agents.SwarmNodeRemoveResp, error) {
	var out agents.SwarmNodeRemoveResp
	err := h.swarmFrame(ctx, agents.CapSwarmNodeRemove, ErrAgentNoSwarmNodeRemove, agents.FrameReqSwarmNodeRemove, req, &out)
	return out, err
}

func (h *RemoteHost) swarmJoinRotate(ctx context.Context) (agents.SwarmJoinRotateResp, error) {
	var out agents.SwarmJoinRotateResp
	err := h.swarmFrame(ctx, agents.CapSwarmJoinRotate, ErrAgentNoJoinRotate, agents.FrameReqSwarmJoinRotate, nil, &out)
	return out, err
}

func (h *LocalHost) removeSupport() error {
	if h.cli == nil || !h.cli.Connected() {
		return ErrNoDocker
	}
	return nil
}

func (h *LocalHost) swarmLeave(ctx context.Context, req agents.SwarmLeaveReq) (agents.SwarmLeaveResp, error) {
	if h.cli == nil || !h.cli.Connected() {
		return agents.SwarmLeaveResp{}, ErrNoDocker
	}
	return swarmwrite.Leave(ctx, h.cli.Raw(), req)
}

func (h *LocalHost) swarmNodeRemove(ctx context.Context, req agents.SwarmNodeRemoveReq) (agents.SwarmNodeRemoveResp, error) {
	if h.cli == nil || !h.cli.Connected() {
		return agents.SwarmNodeRemoveResp{}, ErrNoDocker
	}
	return swarmwrite.NodeRemove(ctx, h.cli.Raw(), req)
}

func (h *LocalHost) swarmJoinRotate(ctx context.Context) (agents.SwarmJoinRotateResp, error) {
	if h.cli == nil || !h.cli.Connected() {
		return agents.SwarmJoinRotateResp{}, ErrNoDocker
	}
	return swarmwrite.RotateJoinTokens(ctx, h.cli.Raw())
}
