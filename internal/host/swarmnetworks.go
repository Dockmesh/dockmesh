package host

import (
	"context"
	"errors"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/swarmwrite"
)

// ErrAgentNoSwarmNetworksWrite: the agent predates the cluster network
// frames.
var ErrAgentNoSwarmNetworksWrite = errors.New("the manager agent is too old to create or remove cluster networks; update it")

type swarmNetworkWriter interface {
	swarmNetworkCreate(ctx context.Context, req agents.SwarmNetworkCreateReq) (agents.SwarmNetworkCreateResp, error)
	swarmNetworkRemove(ctx context.Context, req agents.SwarmNetworkRemoveReq) (agents.SwarmNetworkRemoveResp, error)
}

func (r *Registry) networkWriter(id string) (swarmNetworkWriter, error) {
	h, err := r.Pick(id)
	if err != nil {
		return nil, err
	}
	w, ok := h.(swarmNetworkWriter)
	if !ok {
		return nil, ErrUnknownHost
	}
	return w, nil
}

// SwarmNetworkCreate creates an overlay network through manager host id.
func (r *Registry) SwarmNetworkCreate(ctx context.Context, id string, req agents.SwarmNetworkCreateReq) (agents.SwarmNetworkCreateResp, error) {
	if err := req.Validate(); err != nil {
		return agents.SwarmNetworkCreateResp{}, err
	}
	w, err := r.networkWriter(id)
	if err != nil {
		return agents.SwarmNetworkCreateResp{}, err
	}
	return w.swarmNetworkCreate(ctx, req)
}

// SwarmNetworkRemove removes an overlay network through manager host id.
func (r *Registry) SwarmNetworkRemove(ctx context.Context, id string, req agents.SwarmNetworkRemoveReq) (agents.SwarmNetworkRemoveResp, error) {
	if err := req.Validate(); err != nil {
		return agents.SwarmNetworkRemoveResp{}, err
	}
	w, err := r.networkWriter(id)
	if err != nil {
		return agents.SwarmNetworkRemoveResp{}, err
	}
	return w.swarmNetworkRemove(ctx, req)
}

func (h *RemoteHost) swarmNetworkCreate(ctx context.Context, req agents.SwarmNetworkCreateReq) (agents.SwarmNetworkCreateResp, error) {
	var out agents.SwarmNetworkCreateResp
	err := h.swarmFrame(ctx, agents.CapSwarmNetworksWrite, ErrAgentNoSwarmNetworksWrite, agents.FrameReqSwarmNetworkCreate, req, &out)
	return out, err
}

func (h *RemoteHost) swarmNetworkRemove(ctx context.Context, req agents.SwarmNetworkRemoveReq) (agents.SwarmNetworkRemoveResp, error) {
	var out agents.SwarmNetworkRemoveResp
	err := h.swarmFrame(ctx, agents.CapSwarmNetworksWrite, ErrAgentNoSwarmNetworksWrite, agents.FrameReqSwarmNetworkRemove, req, &out)
	return out, err
}

func (h *LocalHost) swarmNetworkCreate(ctx context.Context, req agents.SwarmNetworkCreateReq) (agents.SwarmNetworkCreateResp, error) {
	if h.cli == nil || !h.cli.Connected() {
		return agents.SwarmNetworkCreateResp{}, ErrNoDocker
	}
	return swarmwrite.NetworkCreate(ctx, h.cli.Raw(), req)
}

func (h *LocalHost) swarmNetworkRemove(ctx context.Context, req agents.SwarmNetworkRemoveReq) (agents.SwarmNetworkRemoveResp, error) {
	if h.cli == nil || !h.cli.Connected() {
		return agents.SwarmNetworkRemoveResp{}, ErrNoDocker
	}
	return swarmwrite.NetworkRemove(ctx, h.cli.Raw(), req)
}
