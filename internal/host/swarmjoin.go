package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/swarmwrite"
)

var (
	// ErrAgentNoSwarmJoin: the agent predates the join frames.
	ErrAgentNoSwarmJoin = errors.New("the agent is too old to join a Swarm through Dockmesh; update it")
	// ErrAgentNoNetProbe: the agent predates the port probe.
	ErrAgentNoNetProbe = errors.New("the agent is too old to check the Swarm ports; update it")
	// ErrJoinUnknown: the joining host did not answer, so it may have
	// joined or not.
	ErrJoinUnknown = errors.New("the host did not answer the join; check the cluster's node list")
)

type swarmJoiner interface {
	joinSupport() error
	netProbe(ctx context.Context, req agents.NetProbeReq) (agents.NetProbeResp, error)
	swarmJoinToken(ctx context.Context) (agents.SwarmJoinTokenResp, error)
	swarmJoin(ctx context.Context, req agents.SwarmJoinReq) (agents.SwarmJoinResp, error)
}

func (r *Registry) joiner(id string) (swarmJoiner, error) {
	h, err := r.Pick(id)
	if err != nil {
		return nil, err
	}
	j, ok := h.(swarmJoiner)
	if !ok {
		return nil, ErrUnknownHost
	}
	return j, nil
}

// SwarmJoinSupport is nil when host id can be probed from and joined
// through Dockmesh: the local host, or an online agent with both frames.
func (r *Registry) SwarmJoinSupport(id string) error {
	j, err := r.joiner(id)
	if err != nil {
		return err
	}
	return j.joinSupport()
}

// NetProbe has host id open a TCP connection to each target.
func (r *Registry) NetProbe(ctx context.Context, id string, req agents.NetProbeReq) (agents.NetProbeResp, error) {
	if err := req.Validate(); err != nil {
		return agents.NetProbeResp{}, err
	}
	j, err := r.joiner(id)
	if err != nil {
		return agents.NetProbeResp{}, err
	}
	resp, err := j.netProbe(ctx, req)
	if err != nil {
		return agents.NetProbeResp{}, err
	}
	return agents.SanitizeProbe(req, resp), nil
}

// SwarmJoinToken reads the worker join token through manager host id.
func (r *Registry) SwarmJoinToken(ctx context.Context, id string) (agents.SwarmJoinTokenResp, error) {
	j, err := r.joiner(id)
	if err != nil {
		return agents.SwarmJoinTokenResp{}, err
	}
	resp, err := j.swarmJoinToken(ctx)
	if err != nil {
		return agents.SwarmJoinTokenResp{}, err
	}
	if !agents.ValidJoinToken(resp.Token) {
		return agents.SwarmJoinTokenResp{}, errors.New("the manager answered without a valid worker join token")
	}
	return resp, nil
}

// SwarmJoin makes host id join a Swarm as a worker.
func (r *Registry) SwarmJoin(ctx context.Context, id string, req agents.SwarmJoinReq) (agents.SwarmJoinResp, error) {
	if err := req.Validate(); err != nil {
		return agents.SwarmJoinResp{}, err
	}
	j, err := r.joiner(id)
	if err != nil {
		return agents.SwarmJoinResp{}, err
	}
	resp, err := j.swarmJoin(ctx, req)
	if err != nil {
		return agents.SwarmJoinResp{}, scrubbedJoinError(err)
	}
	resp.NodeID = agents.SanitizeNodeID(resp.NodeID)
	resp.NodeState = agents.SanitizeNodeState(resp.NodeState)
	return resp, nil
}

// scrubbedJoinError keeps the sentinel err wraps and replaces its text
// with agents.AgentText of it.
func scrubbedJoinError(err error) error {
	msg := agents.AgentText(err.Error())
	for _, sentinel := range []error{ErrJoinUnknown, agents.ErrSwarmWriteRefused, ErrAgentOffline, ErrAgentNoSwarmJoin, ErrNoDocker} {
		if errors.Is(err, sentinel) {
			return &joinError{msg: msg, sentinel: sentinel}
		}
	}
	return errors.New(msg)
}

type joinError struct {
	msg      string
	sentinel error
}

func (e *joinError) Error() string { return e.msg }
func (e *joinError) Unwrap() error { return e.sentinel }

func (h *RemoteHost) joinSupport() error {
	ag, err := h.live()
	if err != nil {
		return err
	}
	if !ag.Hello.Has(agents.CapNetProbe) {
		return ErrAgentNoNetProbe
	}
	if !ag.Hello.Has(agents.CapSwarmJoin) {
		return ErrAgentNoSwarmJoin
	}
	return nil
}

func (h *RemoteHost) netProbe(ctx context.Context, req agents.NetProbeReq) (agents.NetProbeResp, error) {
	var out agents.NetProbeResp
	ag, err := h.live()
	if err != nil {
		return out, err
	}
	if !ag.Hello.Has(agents.CapNetProbe) {
		return out, ErrAgentNoNetProbe
	}
	data, err := h.request(ctx, agents.FrameReqNetProbe, req)
	if err != nil {
		return out, agentAnswerError(err)
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return out, fmt.Errorf("decode %s: %w", agents.FrameReqNetProbe, err)
	}
	return out, nil
}

func (h *RemoteHost) swarmJoinToken(ctx context.Context) (agents.SwarmJoinTokenResp, error) {
	var out agents.SwarmJoinTokenResp
	ag, err := h.live()
	if err != nil {
		return out, err
	}
	if !ag.Hello.Has(agents.CapSwarmJoin) {
		return out, ErrAgentNoSwarmJoin
	}
	data, err := h.request(ctx, agents.FrameReqSwarmJoinToken, nil)
	if err != nil {
		return out, agentAnswerError(err)
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return out, fmt.Errorf("decode %s", agents.FrameReqSwarmJoinToken)
	}
	return out, nil
}

func (h *RemoteHost) swarmJoin(ctx context.Context, req agents.SwarmJoinReq) (agents.SwarmJoinResp, error) {
	var out agents.SwarmJoinResp
	ag, err := h.live()
	if err != nil {
		return out, err
	}
	if !ag.Hello.Has(agents.CapSwarmJoin) {
		return out, ErrAgentNoSwarmJoin
	}
	data, err := h.request(ctx, agents.FrameReqSwarmJoin, req)
	if err != nil {
		if !strings.HasPrefix(err.Error(), "agent: ") {
			return out, ErrJoinUnknown
		}
		return out, agentAnswerError(err)
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return out, fmt.Errorf("decode %s: %w", agents.FrameReqSwarmJoin, err)
	}
	return out, nil
}

func (h *LocalHost) joinSupport() error {
	if h.cli == nil || !h.cli.Connected() {
		return ErrNoDocker
	}
	return nil
}

func (h *LocalHost) netProbe(ctx context.Context, req agents.NetProbeReq) (agents.NetProbeResp, error) {
	return swarmwrite.Probe(ctx, req)
}

func (h *LocalHost) swarmJoinToken(ctx context.Context) (agents.SwarmJoinTokenResp, error) {
	if h.cli == nil || !h.cli.Connected() {
		return agents.SwarmJoinTokenResp{}, ErrNoDocker
	}
	return swarmwrite.JoinToken(ctx, h.cli.Raw())
}

func (h *LocalHost) swarmJoin(ctx context.Context, req agents.SwarmJoinReq) (agents.SwarmJoinResp, error) {
	if h.cli == nil || !h.cli.Connected() {
		return agents.SwarmJoinResp{}, ErrNoDocker
	}
	return swarmwrite.Join(ctx, h.cli.Raw(), req)
}
