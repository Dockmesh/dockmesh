package host

import (
	"context"
	"errors"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/swarmwrite"
)

// ErrAgentNoSwarmObjectsWrite: the agent predates the frames that write
// the secrets and configs of the cluster page.
var ErrAgentNoSwarmObjectsWrite = errors.New("the manager agent is too old to create or remove Swarm secrets and configs; update it")

type swarmObjectWriter interface {
	swarmObjectCreate(ctx context.Context, req agents.UIObjectCreateReq) (agents.UIObjectCreateResp, error)
	swarmObjectRemove(ctx context.Context, req agents.UIObjectRemoveReq) (agents.UIObjectRemoveResp, error)
}

func (r *Registry) objectWriter(id string) (swarmObjectWriter, error) {
	h, err := r.Pick(id)
	if err != nil {
		return nil, err
	}
	w, ok := h.(swarmObjectWriter)
	if !ok {
		return nil, ErrUnknownHost
	}
	return w, nil
}

// SwarmObjectCreate creates a secret or config of the cluster page through
// manager host id.
func (r *Registry) SwarmObjectCreate(ctx context.Context, id string, req agents.UIObjectCreateReq) (agents.UIObjectCreateResp, error) {
	if err := agents.ValidateUIObjectCreate(req); err != nil {
		return agents.UIObjectCreateResp{}, err
	}
	w, err := r.objectWriter(id)
	if err != nil {
		return agents.UIObjectCreateResp{}, err
	}
	return w.swarmObjectCreate(ctx, req)
}

// SwarmObjectRemove removes a secret or config of the cluster page through
// manager host id.
func (r *Registry) SwarmObjectRemove(ctx context.Context, id string, req agents.UIObjectRemoveReq) (agents.UIObjectRemoveResp, error) {
	if err := req.Validate(); err != nil {
		return agents.UIObjectRemoveResp{}, err
	}
	w, err := r.objectWriter(id)
	if err != nil {
		return agents.UIObjectRemoveResp{}, err
	}
	return w.swarmObjectRemove(ctx, req)
}

func (h *RemoteHost) swarmObjectCreate(ctx context.Context, req agents.UIObjectCreateReq) (agents.UIObjectCreateResp, error) {
	var out agents.UIObjectCreateResp
	err := h.swarmFrame(ctx, agents.CapSwarmObjectsWrite, ErrAgentNoSwarmObjectsWrite, agents.FrameReqSwarmObjectCreate, req, &out)
	out.ID = agents.SanitizeObjectID(out.ID)
	return out, err
}

func (h *RemoteHost) swarmObjectRemove(ctx context.Context, req agents.UIObjectRemoveReq) (agents.UIObjectRemoveResp, error) {
	var out agents.UIObjectRemoveResp
	err := h.swarmFrame(ctx, agents.CapSwarmObjectsWrite, ErrAgentNoSwarmObjectsWrite, agents.FrameReqSwarmObjectRemove, req, &out)
	return out, err
}

func (h *LocalHost) swarmObjectCreate(ctx context.Context, req agents.UIObjectCreateReq) (agents.UIObjectCreateResp, error) {
	if h.cli == nil || !h.cli.Connected() {
		return agents.UIObjectCreateResp{}, ErrNoDocker
	}
	return swarmwrite.ObjectCreate(ctx, h.cli.Raw(), req)
}

func (h *LocalHost) swarmObjectRemove(ctx context.Context, req agents.UIObjectRemoveReq) (agents.UIObjectRemoveResp, error) {
	if h.cli == nil || !h.cli.Connected() {
		return agents.UIObjectRemoveResp{}, ErrNoDocker
	}
	return swarmwrite.ObjectRemove(ctx, h.cli.Raw(), req)
}
