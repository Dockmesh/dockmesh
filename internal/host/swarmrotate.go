package host

import (
	"context"
	"errors"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/swarmwrite"
)

// ErrAgentNoSwarmRotate: the agent predates the frame that switches a
// service to a new version of a secret or config.
var ErrAgentNoSwarmRotate = errors.New("the manager agent is too old to rotate Swarm secrets and configs; update it")

type swarmRefsSwitcher interface {
	swarmServiceRefs(ctx context.Context, req agents.SwarmServiceRefsReq) (agents.SwarmWriteResult, error)
}

// SwarmServiceRefs switches one service to the new version of a secret or
// config of the cluster page through manager host id.
func (r *Registry) SwarmServiceRefs(ctx context.Context, id string, req agents.SwarmServiceRefsReq) (agents.SwarmWriteResult, error) {
	if err := req.Validate(); err != nil {
		return agents.SwarmWriteResult{}, err
	}
	h, err := r.Pick(id)
	if err != nil {
		return agents.SwarmWriteResult{}, err
	}
	s, ok := h.(swarmRefsSwitcher)
	if !ok {
		return agents.SwarmWriteResult{}, ErrUnknownHost
	}
	return s.swarmServiceRefs(ctx, req)
}

// SwarmRotates reports whether host id's agent switches services to a new
// version of a secret or config. An offline agent does not.
func (r *Registry) SwarmRotates(id string) bool {
	h, err := r.Pick(id)
	if err != nil {
		return false
	}
	rh, ok := h.(*RemoteHost)
	if !ok {
		return true
	}
	ag, err := rh.live()
	return err == nil && ag.Hello.Has(agents.CapSwarmObjectsRotate)
}

func (h *RemoteHost) swarmServiceRefs(ctx context.Context, req agents.SwarmServiceRefsReq) (agents.SwarmWriteResult, error) {
	var out agents.SwarmWriteResult
	err := h.swarmFrame(ctx, agents.CapSwarmObjectsRotate, ErrAgentNoSwarmRotate, agents.FrameReqSwarmServiceRefs, req, &out)
	return out, err
}

func (h *LocalHost) swarmServiceRefs(ctx context.Context, req agents.SwarmServiceRefsReq) (agents.SwarmWriteResult, error) {
	if h.cli == nil || !h.cli.Connected() {
		return agents.SwarmWriteResult{}, ErrNoDocker
	}
	return swarmwrite.SwitchRefs(ctx, h.cli.Raw(), req)
}
