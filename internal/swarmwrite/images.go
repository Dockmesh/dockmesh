package swarmwrite

import (
	"context"

	"github.com/moby/moby/client"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/imagecheck"
)

// DistributionAPI is the registry lookup an image check uses.
type DistributionAPI interface {
	infoAPI
	DistributionInspect(ctx context.Context, imageRef string, options client.DistributionInspectOptions) (client.DistributionInspectResult, error)
}

// CheckImages reads the registry digest of each image the way the daemon
// resolves it when a service is updated, so the result compares with the
// digest a service spec is pinned to.
func CheckImages(ctx context.Context, cli DistributionAPI, req agents.SwarmImageCheckReq) (agents.SwarmImageCheckResp, error) {
	if err := req.Validate(); err != nil {
		return agents.SwarmImageCheckResp{}, err
	}
	if err := requireManager(ctx, cli); err != nil {
		return agents.SwarmImageCheckResp{}, err
	}
	return imagecheck.DaemonDigests(ctx, cli, req.Images), nil
}
