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
	"strings"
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
	// LabelTCP holds the ports of PortsLabel when the container itself
	// carries it; they count as exposed.
	LabelTCP map[int]bool
	// Service is the Swarm service a task container belongs to.
	Service string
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

// PortsLabel lists more ports a target allows, comma-separated, for images
// that don't EXPOSE the port the site needs. Like TargetLabel it counts only
// when set on the container.
const PortsLabel = "dockmesh.tunnel.ports"

// OptInLabel reports whether key is one of the labels a user sets on a
// container to allow sites to reach it, unlike the other dockmesh. labels,
// which only Dockmesh sets.
func OptInLabel(key string) bool { return key == TargetLabel || key == PortsLabel }

const maxLabelPorts = 64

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
	// Swarm serves RouteSwarmTask grants; nil refuses them.
	Swarm SwarmResolver
	Now   func() time.Time

	replay replayCache
	swarm  swarmState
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
	switch r.Kind {
	case "":
	case RouteSwarmTask:
		return a.authorizeSwarm(ctx, r, now)
	default:
		return Target{}, ErrRouteKind
	}
	if !containerRef.MatchString(r.Container) || r.Cluster != "" || r.Node != "" || r.Service != "" || len(r.Tasks) > 0 {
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
	addrs, err := a.hostAddrs()
	if err != nil {
		return Target{}, err
	}
	return pickTarget(info, r.Port, addrs, a.allowLoopback)
}

func (a *Authorizer) hostAddrs() (map[netip.Addr]bool, error) {
	local := a.localAddrs
	if local == nil {
		local = hostAddrs
	}
	addrs, err := local()
	if err != nil {
		return nil, fmt.Errorf("list host addresses: %w", err)
	}
	return addrs, nil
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
	if !info.ExposedTCP[port] && !info.LabelTCP[port] {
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
	info := ContainerInfo{ExposedTCP: map[int]bool{}, LabelTCP: map[int]bool{}}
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
		consent(&info, d.imageLabels(ctx, c.Image), c.Config.Labels)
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

// imageLabels returns the labels of image, or nil when it can't be read.
func (d DockerResolver) imageLabels(ctx context.Context, image string) map[string]string {
	res, err := d.Client.ImageInspect(ctx, image)
	if err != nil {
		return nil
	}
	if res.Config == nil || res.Config.Labels == nil {
		return map[string]string{}
	}
	return res.Config.Labels
}

// consent fills OptIn and LabelTCP from the container's own labels. A
// container inherits its image's labels, so a label the image carries
// counts only when the container sets a different value; when the image
// can't be read (fromImage nil), neither counts.
func consent(info *ContainerInfo, fromImage, labels map[string]string) {
	if fromImage == nil {
		return
	}
	info.OptIn = labels[TargetLabel] == "true" && fromImage[TargetLabel] == ""
	if v, ok := labels[PortsLabel]; ok && v != fromImage[PortsLabel] {
		info.LabelTCP = parsePorts(v)
	}
}

// parsePorts reads a PortsLabel value; any malformed entry voids the whole
// label, so a typo never allows a port the user did not mean.
func parsePorts(v string) map[int]bool {
	out := map[int]bool{}
	parts := strings.Split(v, ",")
	if len(parts) > maxLabelPorts {
		return map[int]bool{}
	}
	for _, p := range parts {
		p = strings.TrimSpace(p)
		n, err := strconv.Atoi(p)
		if err != nil || strings.TrimLeft(p, "0123456789") != "" || n < 1 || n > 65535 {
			return map[int]bool{}
		}
		out[n] = true
	}
	return out
}

// bridgeOf returns the interface of a bridge network when ip lies inside
// one of its IPAM subnets, else "".
func (d DockerResolver) bridgeOf(ctx context.Context, id string, ip netip.Addr) string {
	n, err := d.Client.NetworkInspect(ctx, id, client.NetworkInspectOptions{})
	if err != nil {
		return ""
	}
	return d.bridgeOfNet(n.Network, ip)
}

func (d DockerResolver) bridgeOfNet(n network.Inspect, ip netip.Addr) string {
	if n.Driver != "bridge" {
		return ""
	}
	inside := false
	for _, c := range n.IPAM.Config {
		if c.Subnet.IsValid() && c.Subnet.Contains(ip) {
			inside = true
		}
	}
	if !inside {
		return ""
	}
	br := bridgeName(n.Name, n.ID, n.Options)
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
