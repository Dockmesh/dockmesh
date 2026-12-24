package compose

import (
	"context"
	"fmt"

	composetypes "github.com/compose-spec/compose-go/v2/types"
	"github.com/moby/moby/api/types/container"
	dnetwork "github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
)

// ServiceContainerConfig returns the create config a deploy of the
// project would use for one service, so callers that replace a single
// service's containers (the image updater) stay in line with compose.yaml.
func ServiceContainerConfig(ctx context.Context, cli *client.Client, proj *composetypes.Project, serviceName string) (*container.Config, *container.HostConfig, *dnetwork.NetworkingConfig, *composetypes.ServiceConfig, error) {
	svc, ok := proj.Services[serviceName]
	if !ok {
		return nil, nil, nil, nil, fmt.Errorf("service %q not found in project %s", serviceName, proj.Name)
	}
	if err := checkMountLinks(ctx, cli, proj); err != nil {
		return nil, nil, nil, nil, err
	}
	cfg, hostCfg, netCfg, err := joinedContainerConfig(ctx, cli, proj, svc, projectNetworkNames(proj))
	if err != nil {
		return nil, nil, nil, nil, err
	}
	return cfg, hostCfg, netCfg, &svc, nil
}

// ServiceContainers lists every container of one stack service, running
// or not, ordered by replica index.
func ServiceContainers(ctx context.Context, cli *client.Client, stackName, serviceName string) ([]container.Summary, error) {
	cs, err := listServiceContainers(ctx, cli, stackName, serviceName)
	if err != nil {
		return nil, err
	}
	sortByReplicaIndex(cs, stackName, serviceName)
	return cs, nil
}

func projectNetworkNames(proj *composetypes.Project) map[string]string {
	names := make(map[string]string, len(proj.Networks))
	for key, net := range proj.Networks {
		actual := net.Name
		if actual == "" {
			actual = proj.Name + "_" + key
		}
		names[key] = actual
	}
	return names
}
