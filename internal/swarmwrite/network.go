package swarmwrite

import (
	"context"
	"fmt"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/dockmesh/dockmesh/internal/agents"
)

// NetworkAPI is the part of the Docker client the network frames use.
type NetworkAPI interface {
	infoAPI
	NetworkList(ctx context.Context, options client.NetworkListOptions) (client.NetworkListResult, error)
	NetworkInspect(ctx context.Context, networkID string, options client.NetworkInspectOptions) (client.NetworkInspectResult, error)
	NetworkCreate(ctx context.Context, name string, options client.NetworkCreateOptions) (client.NetworkCreateResult, error)
	NetworkRemove(ctx context.Context, networkID string, options client.NetworkRemoveOptions) (client.NetworkRemoveResult, error)
}

const networkTimeout = 45 * time.Second

// NetworkCreate creates one overlay network with Swarm scope. Only the
// request's fields reach the daemon; a name any network already has is
// refused, since Docker allows duplicates and services would then attach
// to either.
func NetworkCreate(ctx context.Context, cli NetworkAPI, req agents.SwarmNetworkCreateReq) (agents.SwarmNetworkCreateResp, error) {
	ctx, cancel := context.WithTimeout(ctx, networkTimeout)
	defer cancel()
	if err := req.Validate(); err != nil {
		return agents.SwarmNetworkCreateResp{}, err
	}
	if err := requireManager(ctx, cli); err != nil {
		return agents.SwarmNetworkCreateResp{}, err
	}
	subnet, gateway, _ := req.IPAM()
	list, err := cli.NetworkList(ctx, client.NetworkListOptions{Filters: client.Filters{}.Add("name", req.Name)})
	if err != nil {
		return agents.SwarmNetworkCreateResp{}, fmt.Errorf("list networks: %w", err)
	}
	for _, n := range list.Items {
		if n.Name == req.Name {
			return agents.SwarmNetworkCreateResp{}, fmt.Errorf("%w: a network named %s exists", agents.ErrSwarmWriteRefused, req.Name)
		}
	}
	opts := client.NetworkCreateOptions{
		Driver:     "overlay",
		Scope:      "swarm",
		Attachable: req.Attachable,
		Internal:   req.Internal,
		Labels:     req.Labels,
	}
	if req.Encrypted {
		opts.Options = map[string]string{"encrypted": ""}
	}
	if subnet.IsValid() {
		cfg := network.IPAMConfig{Subnet: subnet}
		if gateway.IsValid() {
			cfg.Gateway = gateway
		}
		opts.IPAM = &network.IPAM{Driver: "default", Config: []network.IPAMConfig{cfg}}
	}
	res, err := cli.NetworkCreate(ctx, req.Name, opts)
	if err != nil {
		return agents.SwarmNetworkCreateResp{}, fmt.Errorf("create network: %w", err)
	}
	return agents.SwarmNetworkCreateResp{ID: res.ID, Name: req.Name}, nil
}

// NetworkRemove removes one overlay network that no stack created. The
// daemon itself refuses while services use it.
func NetworkRemove(ctx context.Context, cli NetworkAPI, req agents.SwarmNetworkRemoveReq) (agents.SwarmNetworkRemoveResp, error) {
	ctx, cancel := context.WithTimeout(ctx, networkTimeout)
	defer cancel()
	if err := req.Validate(); err != nil {
		return agents.SwarmNetworkRemoveResp{}, err
	}
	if err := requireManager(ctx, cli); err != nil {
		return agents.SwarmNetworkRemoveResp{}, err
	}
	res, err := cli.NetworkInspect(ctx, req.ID, client.NetworkInspectOptions{Scope: "swarm"})
	if cerrdefs.IsNotFound(err) {
		return agents.SwarmNetworkRemoveResp{}, fmt.Errorf("%w: network %s is not in the Swarm", agents.ErrSwarmWriteRefused, req.Name)
	}
	if err != nil {
		return agents.SwarmNetworkRemoveResp{}, fmt.Errorf("inspect network: %w", err)
	}
	n := res.Network
	out := agents.SwarmNetworkRemoveResp{ID: n.ID, Name: n.Name}
	switch {
	case n.ID != req.ID || n.Name != req.Name:
		return out, fmt.Errorf("%w: network %s changed; load the list again", agents.ErrSwarmWriteRefused, req.Name)
	case n.Scope != "swarm" || n.Driver != "overlay":
		return out, fmt.Errorf("%w: %s is no overlay network of the Swarm", agents.ErrSwarmWriteRefused, n.Name)
	case n.Ingress || agents.ReservedNetworkName(n.Name):
		return out, fmt.Errorf("%w: %s is a network of Docker itself", agents.ErrSwarmWriteRefused, n.Name)
	case n.Labels[agents.LabelStackNamespace] != "":
		return out, fmt.Errorf("%w: %s belongs to stack %s; remove it from the stack", agents.ErrSwarmWriteRefused, n.Name, n.Labels[agents.LabelStackNamespace])
	}
	if _, err := cli.NetworkRemove(ctx, n.ID, client.NetworkRemoveOptions{}); err != nil {
		return out, fmt.Errorf("remove network: %w", err)
	}
	return out, nil
}
