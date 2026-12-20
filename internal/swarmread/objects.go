package swarmread

import (
	"context"
	"encoding/json"
	"fmt"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/client"

	"github.com/dockmesh/dockmesh/internal/agents"
)

// ObjectsAPI is the part of the Docker client the secret and config
// frames use.
type ObjectsAPI interface {
	infoAPI
	ServiceList(ctx context.Context, options client.ServiceListOptions) (client.ServiceListResult, error)
	SecretList(ctx context.Context, options client.SecretListOptions) (client.SecretListResult, error)
	ConfigList(ctx context.Context, options client.ConfigListOptions) (client.ConfigListResult, error)
	ConfigInspect(ctx context.Context, id string, options client.ConfigInspectOptions) (client.ConfigInspectResult, error)
}

// Objects answers FrameReqSwarmObjects and FrameReqSwarmConfigContent on a
// manager. The list never carries data; a config's data leaves the host
// only through the content frame, one config by id.
func Objects(ctx context.Context, cli ObjectsAPI, frameType string, payload json.RawMessage) (any, error) {
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	if _, err := requireManager(ctx, cli); err != nil {
		return nil, err
	}
	switch frameType {
	case agents.FrameReqSwarmObjects:
		secrets, err := cli.SecretList(ctx, client.SecretListOptions{})
		if err != nil {
			return nil, err
		}
		configs, err := cli.ConfigList(ctx, client.ConfigListOptions{})
		if err != nil {
			return nil, err
		}
		svcs, err := cli.ServiceList(ctx, client.ServiceListOptions{})
		if err != nil {
			return nil, err
		}
		return agents.SwarmObjectsFrom(secrets.Items, configs.Items, svcs.Items), nil

	case agents.FrameReqSwarmConfigContent:
		var req agents.SwarmConfigContentReq
		if err := json.Unmarshal(payload, &req); err != nil || agents.SanitizeObjectID(req.ID) == "" {
			return nil, errInvalidID
		}
		res, err := cli.ConfigInspect(ctx, req.ID, client.ConfigInspectOptions{})
		if cerrdefs.IsNotFound(err) {
			return nil, agents.ErrSwarmObjectNotFound
		}
		if err != nil {
			return nil, err
		}
		c := res.Config
		// Inspect resolves names and id prefixes too; only the exact id
		// the server asked for is answered.
		if c.ID != req.ID {
			return nil, agents.ErrSwarmObjectNotFound
		}
		if len(c.Spec.Data) > agents.MaxConfigBytes {
			return nil, fmt.Errorf("config %s is larger than %d bytes", c.ID, agents.MaxConfigBytes)
		}
		return agents.SwarmConfigContentResp{ID: c.ID, Name: c.Spec.Name, Data: c.Spec.Data}, nil
	}
	return nil, fmt.Errorf("unknown swarm frame %q", frameType)
}
