package tunnel

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"time"

	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
)

// ContainerInfo is what the authorizer needs to know about a dial target.
type ContainerInfo struct {
	Running     bool
	NetworkMode string
	// ExposedTCP holds the TCP ports from EXPOSE, --expose and published
	// ports.
	ExposedTCP map[int]bool
	// IPs holds only addresses on Docker-managed bridge or overlay networks
	// that lie inside the network's IPAM subnet; macvlan and ipvlan
	// addresses are LAN addresses and never a dial target.
	IPs []netip.Addr
	// OptIn is true when the container carries TargetLabel=true.
	OptIn bool
}

// TargetLabel marks a container as a tunnel target. EXPOSE alone is chosen
// by the image author, so it does not count as consent.
const TargetLabel = "dockmesh.tunnel"

// ContainerResolver looks a container up on the agent's own Docker daemon.
type ContainerResolver interface {
	Inspect(ctx context.Context, ref string) (ContainerInfo, error)
}

// Authorizer decides on the agent which dials a stream may make: only a
// running, opted-in container on this host, on a TCP port it exposes, at an
// address on a Docker bridge or overlay network. It never dials an address
// the server names, the host's own addresses or the Docker socket.
type Authorizer struct {
	ServerKey ed25519.PublicKey
	Self      string
	Resolver  ContainerResolver
	Now       func() time.Time

	replay replayCache
	// allowLoopback lets tests dial a listener on 127.0.0.1.
	allowLoopback bool
}

var (
	ErrBadContainerRef = errors.New("invalid container reference")
	ErrNotRunning      = errors.New("container not running")
	ErrPortNotExposed  = errors.New("port not exposed by container")
	ErrHostNetwork     = errors.New("container uses the host network")
	ErrNoContainerIP   = errors.New("container has no address on a Docker bridge or overlay network")
	ErrNotOptedIn      = errors.New("container lacks the label " + TargetLabel + "=true")
	ErrNoResolver      = errors.New("docker not available on the agent")
)

var containerRef = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)

// Authorize verifies token and returns the TCP address to dial.
func (a *Authorizer) Authorize(ctx context.Context, token string) (string, error) {
	now := time.Now()
	if a.Now != nil {
		now = a.Now()
	}
	r, err := parseRoute(token, a.ServerKey, a.Self, now)
	if err != nil {
		return "", err
	}
	if err := a.replay.use(r, now); err != nil {
		return "", err
	}
	if !containerRef.MatchString(r.Container) {
		return "", ErrBadContainerRef
	}
	if r.Port < 1 || r.Port > 65535 {
		return "", ErrPortNotExposed
	}
	if a.Resolver == nil {
		return "", ErrNoResolver
	}
	info, err := a.Resolver.Inspect(ctx, r.Container)
	if err != nil {
		return "", fmt.Errorf("inspect %s: %w", r.Container, err)
	}
	return pickAddr(info, r.Port, a.allowLoopback)
}

func pickAddr(info ContainerInfo, port int, loopback bool) (string, error) {
	if !info.OptIn {
		return "", ErrNotOptedIn
	}
	if !info.Running {
		return "", ErrNotRunning
	}
	if info.NetworkMode == "host" {
		return "", ErrHostNetwork
	}
	if !info.ExposedTCP[port] {
		return "", ErrPortNotExposed
	}
	for _, ip := range info.IPs {
		ip = ip.Unmap()
		if ip.IsValid() && !ip.IsUnspecified() && (loopback || !ip.IsLoopback()) && !ip.IsLinkLocalUnicast() && !ip.IsMulticast() {
			return net.JoinHostPort(ip.String(), strconv.Itoa(port)), nil
		}
	}
	return "", ErrNoContainerIP
}

// DockerResolver resolves containers through the Docker API.
type DockerResolver struct{ Client client.APIClient }

func (d DockerResolver) Inspect(ctx context.Context, ref string) (ContainerInfo, error) {
	res, err := d.Client.ContainerInspect(ctx, ref, client.ContainerInspectOptions{})
	if err != nil {
		return ContainerInfo{}, err
	}
	c := res.Container
	info := ContainerInfo{ExposedTCP: map[int]bool{}}
	if c.State != nil {
		info.Running = c.State.Running
	}
	if c.HostConfig != nil {
		info.NetworkMode = string(c.HostConfig.NetworkMode)
		for p := range c.HostConfig.PortBindings {
			addPort(info.ExposedTCP, p)
		}
	}
	if c.Config != nil {
		for p := range c.Config.ExposedPorts {
			addPort(info.ExposedTCP, p)
		}
		info.OptIn = c.Config.Labels[TargetLabel] == "true"
	}
	if c.NetworkSettings != nil {
		for _, name := range slices.Sorted(maps.Keys(c.NetworkSettings.Networks)) {
			ep := c.NetworkSettings.Networks[name]
			if ep == nil || !ep.IPAddress.IsValid() || ep.NetworkID == "" {
				continue
			}
			if d.managedSubnet(ctx, ep.NetworkID, ep.IPAddress) {
				info.IPs = append(info.IPs, ep.IPAddress)
			}
		}
	}
	return info, nil
}

// managedSubnet reports whether ip is on a bridge or overlay network and
// inside one of its IPAM subnets.
func (d DockerResolver) managedSubnet(ctx context.Context, id string, ip netip.Addr) bool {
	n, err := d.Client.NetworkInspect(ctx, id, client.NetworkInspectOptions{})
	if err != nil {
		return false
	}
	if n.Network.Driver != "bridge" && n.Network.Driver != "overlay" {
		return false
	}
	for _, c := range n.Network.IPAM.Config {
		if c.Subnet.IsValid() && c.Subnet.Contains(ip) {
			return true
		}
	}
	return false
}

func addPort(dst map[int]bool, p network.Port) {
	if p.Proto() == network.TCP {
		dst[int(p.Num())] = true
	}
}
