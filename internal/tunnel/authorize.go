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
	// Endpoints holds only addresses on Docker bridge networks that lie
	// inside the network's IPAM subnet, with the bridge interface the dial
	// is bound to. macvlan and ipvlan addresses are LAN addresses, and an
	// overlay address is not routed from the host's network namespace, so
	// neither is ever a dial target.
	Endpoints []Endpoint
	// OptIn is true when the container itself carries TargetLabel=true and
	// its image does not.
	OptIn bool
}

// Endpoint is a container address and the bridge interface it lives on.
type Endpoint struct {
	IP     netip.Addr
	Bridge string
}

// Target is what the agent dials: Addr through the interface Bridge.
type Target struct {
	Addr   string
	Bridge string
}

// TargetLabel marks a container as a tunnel target. EXPOSE and image labels
// are chosen by the image author, so neither counts as consent; only a label
// set on the container does.
const TargetLabel = "dockmesh.tunnel"

// ContainerResolver looks a container up on the agent's own Docker daemon.
type ContainerResolver interface {
	Inspect(ctx context.Context, ref string) (ContainerInfo, error)
}

// Authorizer decides on the agent which dials a stream may make: only a
// running, opted-in container on this host, on a TCP port it exposes, at an
// address on a Docker bridge network. It never dials an address
// the server names, the host's own addresses or the Docker socket.
type Authorizer struct {
	ServerKey ed25519.PublicKey
	Self      string
	Resolver  ContainerResolver
	Now       func() time.Time

	replay replayCache
	// allowLoopback lets tests dial a listener on 127.0.0.1; localAddrs
	// replaces hostAddrs in tests.
	allowLoopback bool
	localAddrs    func() (map[netip.Addr]bool, error)
}

var (
	ErrBadContainerRef = errors.New("invalid container reference")
	ErrNotRunning      = errors.New("container not running")
	ErrPortNotExposed  = errors.New("port not exposed by container")
	ErrHostNetwork     = errors.New("container uses the host network")
	ErrNoContainerIP   = errors.New("container has no address on a Docker bridge network")
	ErrNotOptedIn      = errors.New("container lacks the label " + TargetLabel + "=true")
	ErrNoResolver      = errors.New("docker not available on the agent")
)

var containerRef = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)

// Authorize verifies token and returns the target to dial.
func (a *Authorizer) Authorize(ctx context.Context, token string) (Target, error) {
	now := time.Now()
	if a.Now != nil {
		now = a.Now()
	}
	r, err := parseRoute(token, a.ServerKey, a.Self, now)
	if err != nil {
		return Target{}, err
	}
	if err := a.replay.use(r, now); err != nil {
		return Target{}, err
	}
	if !containerRef.MatchString(r.Container) {
		return Target{}, ErrBadContainerRef
	}
	if r.Port < 1 || r.Port > 65535 {
		return Target{}, ErrPortNotExposed
	}
	if a.Resolver == nil {
		return Target{}, ErrNoResolver
	}
	info, err := a.Resolver.Inspect(ctx, r.Container)
	if err != nil {
		return Target{}, fmt.Errorf("inspect %s: %w", r.Container, err)
	}
	local := a.localAddrs
	if local == nil {
		local = hostAddrs
	}
	addrs, err := local()
	if err != nil {
		return Target{}, fmt.Errorf("list host addresses: %w", err)
	}
	return pickTarget(info, r.Port, addrs, a.allowLoopback)
}

// hostAddrs returns the addresses of the host's own interfaces. A bridge
// subnet chosen wide enough can hold one of them, and a dial to it would
// reach the host instead of the container.
func hostAddrs() (map[netip.Addr]bool, error) {
	out := map[netip.Addr]bool{}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	for _, a := range addrs {
		if p, err := netip.ParsePrefix(a.String()); err == nil {
			out[p.Addr().Unmap()] = true
		}
	}
	return out, nil
}

func pickTarget(info ContainerInfo, port int, local map[netip.Addr]bool, loopback bool) (Target, error) {
	if !info.OptIn {
		return Target{}, ErrNotOptedIn
	}
	if !info.Running {
		return Target{}, ErrNotRunning
	}
	if info.NetworkMode == "host" {
		return Target{}, ErrHostNetwork
	}
	if !info.ExposedTCP[port] {
		return Target{}, ErrPortNotExposed
	}
	for _, ep := range info.Endpoints {
		ip := ep.IP.Unmap()
		if !ip.IsValid() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() || ip.IsMulticast() || ep.Bridge == "" {
			continue
		}
		if !loopback && (ip.IsLoopback() || local[ip]) {
			continue
		}
		return Target{Addr: net.JoinHostPort(ip.String(), strconv.Itoa(port)), Bridge: ep.Bridge}, nil
	}
	return Target{}, ErrNoContainerIP
}

// DockerResolver resolves containers through the Docker API.
type DockerResolver struct {
	Client client.APIClient
	// bridgesNIC replaces the package's check in tests.
	bridgesNIC func(string) bool
}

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
		info.OptIn = c.Config.Labels[TargetLabel] == "true" && !d.imageOptsIn(ctx, c.Image)
	}
	if c.NetworkSettings != nil {
		for _, name := range slices.Sorted(maps.Keys(c.NetworkSettings.Networks)) {
			ep := c.NetworkSettings.Networks[name]
			if ep == nil || !ep.IPAddress.IsValid() || ep.NetworkID == "" {
				continue
			}
			if br := d.bridgeOf(ctx, ep.NetworkID, ep.IPAddress); br != "" {
				info.Endpoints = append(info.Endpoints, Endpoint{IP: ep.IPAddress, Bridge: br})
			}
		}
	}
	return info, nil
}

// imageOptsIn reports whether the image carries the target label, which a
// container inherits. Fails closed when the image can't be read.
func (d DockerResolver) imageOptsIn(ctx context.Context, image string) bool {
	res, err := d.Client.ImageInspect(ctx, image)
	if err != nil {
		return true
	}
	return res.Config != nil && res.Config.Labels[TargetLabel] != ""
}

// bridgeOf returns the interface of a bridge network when ip lies inside
// one of its IPAM subnets, else "".
func (d DockerResolver) bridgeOf(ctx context.Context, id string, ip netip.Addr) string {
	n, err := d.Client.NetworkInspect(ctx, id, client.NetworkInspectOptions{})
	if err != nil || n.Network.Driver != "bridge" {
		return ""
	}
	inside := false
	for _, c := range n.Network.IPAM.Config {
		if c.Subnet.IsValid() && c.Subnet.Contains(ip) {
			inside = true
		}
	}
	if !inside {
		return ""
	}
	br := bridgeName(n.Network.Name, n.Network.ID, n.Network.Options)
	check := bridgesNIC
	if d.bridgesNIC != nil {
		check = d.bridgesNIC
	}
	if br == "" || check(br) {
		return ""
	}
	return br
}

// bridgeName follows Docker's naming of bridge interfaces.
func bridgeName(name, id string, opts map[string]string) string {
	if br := opts["com.docker.network.bridge.name"]; br != "" {
		return br
	}
	if name == "bridge" {
		return "docker0"
	}
	if len(id) < 12 {
		return ""
	}
	return "br-" + id[:12]
}

func addPort(dst map[int]bool, p network.Port) {
	if p.Proto() == network.TCP {
		dst[int(p.Num())] = true
	}
}
