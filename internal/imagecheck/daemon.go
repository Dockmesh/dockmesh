package imagecheck

import (
	"context"
	"errors"
	"strings"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/client"

	"github.com/dockmesh/dockmesh/internal/agents"
)

// Distributor is the daemon's registry lookup.
type Distributor interface {
	DistributionInspect(ctx context.Context, imageRef string, options client.DistributionInspectOptions) (client.DistributionInspectResult, error)
}

// daemonTimeout bounds the lookup of one image through a daemon.
var daemonTimeout = 30 * time.Second

// DaemonDigests reads the registry digest of each image through a Docker
// daemon, which reaches registries the way its pulls do (mirrors,
// insecure registries, proxies). Each lookup also reads the manifest,
// which Docker Hub counts as a pull.
func DaemonDigests(ctx context.Context, cli Distributor, images []agents.SwarmImageRef) agents.SwarmImageCheckResp {
	out := agents.SwarmImageCheckResp{Results: []agents.SwarmImageDigest{}}
	for _, ref := range images {
		c, cancel := context.WithTimeout(ctx, daemonTimeout)
		res, err := cli.DistributionInspect(c, ref.Image, client.DistributionInspectOptions{EncodedRegistryAuth: ref.RegistryAuth})
		cancel()
		d := agents.SwarmImageDigest{Image: ref.Image}
		if err != nil {
			d.Error = daemonReason(err)
		} else {
			d.Digest = string(res.Descriptor.Digest)
		}
		out.Results = append(out.Results, d)
	}
	return out
}

// daemonReason names why a lookup failed in a few words; the daemon's
// text can carry internal registry addresses.
func daemonReason(err error) string {
	msg := strings.ToLower(err.Error())
	switch {
	case cerrdefs.IsUnauthorized(err) || cerrdefs.IsPermissionDenied(err) || strings.Contains(msg, "unauthorized") || strings.Contains(msg, "denied"):
		return ErrDenied.Error()
	case cerrdefs.IsNotFound(err) || strings.Contains(msg, "manifest unknown") || strings.Contains(msg, "not found"):
		return ErrNotFound.Error()
	case errors.Is(err, context.DeadlineExceeded) || strings.Contains(msg, "timeout"):
		return "the registry did not answer in time"
	case strings.Contains(msg, "toomanyrequests") || strings.Contains(msg, "429"):
		return ErrRateLimited.Error()
	}
	return ErrUnreachable.Error()
}
