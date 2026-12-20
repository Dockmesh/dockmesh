package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/swarmread"
)

// ErrAgentNoSwarmObjects: the agent predates the secret and config frames.
var ErrAgentNoSwarmObjects = errors.New("the manager agent is too old to list Swarm secrets and configs; update it")

type swarmObjectReader interface {
	swarmObjects(ctx context.Context, frameType string, payload any) (json.RawMessage, error)
}

func (r *Registry) objectReader(id string) (swarmObjectReader, error) {
	h, err := r.Pick(id)
	if err != nil {
		return nil, err
	}
	or, ok := h.(swarmObjectReader)
	if !ok {
		return nil, ErrUnknownHost
	}
	return or, nil
}

// SwarmObjects lists the Swarm's secrets and configs with their consumers
// through manager host id. No data is read.
func (r *Registry) SwarmObjects(ctx context.Context, id string) (agents.SwarmObjectsResp, error) {
	or, err := r.objectReader(id)
	if err != nil {
		return agents.SwarmObjectsResp{}, err
	}
	data, err := or.swarmObjects(ctx, agents.FrameReqSwarmObjects, nil)
	if err != nil {
		return agents.SwarmObjectsResp{}, err
	}
	var out agents.SwarmObjectsResp
	if err := json.Unmarshal(data, &out); err != nil {
		return agents.SwarmObjectsResp{}, fmt.Errorf("decode %s: %w", agents.FrameReqSwarmObjects, err)
	}
	return agents.SanitizeSwarmObjects(out), nil
}

// SwarmConfigContent reads the data of config configID through manager
// host id.
func (r *Registry) SwarmConfigContent(ctx context.Context, id, configID string) (agents.SwarmConfigContentResp, error) {
	req := agents.SwarmConfigContentReq{ID: agents.SanitizeObjectID(configID)}
	if req.ID == "" {
		return agents.SwarmConfigContentResp{}, agents.ErrSwarmObjectNotFound
	}
	or, err := r.objectReader(id)
	if err != nil {
		return agents.SwarmConfigContentResp{}, err
	}
	data, err := or.swarmObjects(ctx, agents.FrameReqSwarmConfigContent, req)
	if err != nil {
		return agents.SwarmConfigContentResp{}, err
	}
	var out agents.SwarmConfigContentResp
	if err := json.Unmarshal(data, &out); err != nil {
		return agents.SwarmConfigContentResp{}, fmt.Errorf("decode %s: %w", agents.FrameReqSwarmConfigContent, err)
	}
	out, ok := agents.SanitizeConfigContent(req, out)
	if !ok {
		return agents.SwarmConfigContentResp{}, fmt.Errorf("decode %s: answer does not match the request", agents.FrameReqSwarmConfigContent)
	}
	return out, nil
}

func (h *RemoteHost) swarmObjects(ctx context.Context, frameType string, payload any) (json.RawMessage, error) {
	ag, err := h.live()
	if err != nil {
		return nil, err
	}
	if !ag.Hello.Has(agents.CapSwarmObjects) {
		return nil, ErrAgentNoSwarmObjects
	}
	data, err := h.request(ctx, frameType, payload)
	if err != nil {
		err = agentAnswerError(err)
		if err.Error() == agents.ErrSwarmObjectNotFound.Error() {
			return nil, agents.ErrSwarmObjectNotFound
		}
		return nil, err
	}
	return data, nil
}

func (h *LocalHost) swarmObjects(ctx context.Context, frameType string, payload any) (json.RawMessage, error) {
	if h.cli == nil || !h.cli.Connected() {
		return nil, ErrNoDocker
	}
	var raw json.RawMessage
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		raw = b
	}
	out, err := swarmread.Objects(ctx, h.cli.Raw(), frameType, raw)
	if err != nil {
		return nil, err
	}
	return json.Marshal(out)
}
