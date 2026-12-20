package proxy

import (
	"errors"
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"
)

var (
	ErrInvalidUpstream = errors.New("upstream must be host:port, e.g. 127.0.0.1:8080 or app.lan:3000")
	ErrAdminUpstream   = errors.New("upstream points at the proxy's own admin API")
	ErrInvalidHost     = errors.New("host must be a domain name or address like app.example.com (localhost, loopback addresses and a bare * are not allowed)")
)

var (
	hostnameRe = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9_-]*[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9_-]*[A-Za-z0-9])?)*$`)
	numericRe  = regexp.MustCompile(`^(0[xX][0-9A-Fa-f]+|[0-9]+)$`)
)

// checkUpstream accepts a plain host:port dial address. Schemes, paths,
// Caddy placeholders, network prefixes (`tcp/`) and unix sockets are
// refused, as is the admin API, which a route would otherwise publish
// to anyone who can reach the proxy.
func checkUpstream(dial string) error {
	host, portStr, err := net.SplitHostPort(dial)
	if err != nil || host == "" {
		return ErrInvalidUpstream
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 || strconv.Itoa(port) != portStr {
		return ErrInvalidUpstream
	}
	ip := net.ParseIP(host)
	if ip == nil {
		if len(host) > 253 || !hostnameRe.MatchString(host) {
			return ErrInvalidUpstream
		}
		// `127.1`, `2130706433` and `0x7f000001` are IPv4 in inet_aton
		// form to a libc resolver.
		labels := strings.Split(host, ".")
		if numericRe.MatchString(labels[len(labels)-1]) {
			return ErrInvalidUpstream
		}
	}
	// Names are refused on the admin port outright: a DNS check here
	// could be answered differently when Caddy dials.
	if port == adminPort && (ip == nil || ip.IsLoopback() || ip.IsUnspecified()) {
		return ErrAdminUpstream
	}
	return nil
}

// checkRouteHost refuses hosts that would make a route match requests
// addressed to the admin API (its Host allow-list is localhost and
// 127.0.0.1) or catch every request.
// CheckRouteHost refuses a route host that is no name or address Caddy
// can serve a site for.
func CheckRouteHost(host string) error { return checkRouteHost(host) }

func checkRouteHost(host string) error {
	h := strings.ToLower(strings.TrimSuffix(host, "."))
	h = strings.TrimPrefix(h, "*.")
	if h == "" || h == "*" || h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return ErrInvalidHost
	}
	if ip := net.ParseIP(strings.Trim(h, "[]")); ip != nil {
		if ip.IsLoopback() || ip.IsUnspecified() {
			return ErrInvalidHost
		}
		return nil
	}
	if len(h) > 253 || !hostnameRe.MatchString(h) {
		return ErrInvalidHost
	}
	return nil
}

// ContainerTarget is a site upstream that is a container on an agent host,
// reached through the agent tunnel. The agent resolves the container's
// address at every connection, so a recreated container keeps its routes.
type ContainerTarget struct {
	HostID    string `json:"host_id"`
	Container string `json:"container"`
	Port      int    `json:"port"`
}

// containerPrefix marks a container target in the upstream column:
// container:<host id>/<container name>:<port>.
const containerPrefix = "container:"

var (
	ErrInvalidContainerTarget = errors.New("container target must be container:<host id>/<container name>:<port>")
	hostIDRe                  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$`)
	containerNameRe           = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)
)

// Upstream is the target's form in the upstream column.
func (t ContainerTarget) Upstream() string {
	return containerPrefix + t.HostID + "/" + t.Container + ":" + strconv.Itoa(t.Port)
}

// IsContainerUpstream reports whether s uses the container target form,
// valid or not.
func IsContainerUpstream(s string) bool { return strings.HasPrefix(s, containerPrefix) }

// ParseContainerUpstream reads a container target. Server-local
// containers are not targets: the server reaches them by address.
func ParseContainerUpstream(s string) (ContainerTarget, error) {
	rest, ok := strings.CutPrefix(s, containerPrefix)
	if !ok {
		return ContainerTarget{}, ErrInvalidContainerTarget
	}
	hostID, ref, ok := strings.Cut(rest, "/")
	if !ok || !hostIDRe.MatchString(hostID) || hostID == "local" {
		return ContainerTarget{}, ErrInvalidContainerTarget
	}
	i := strings.LastIndexByte(ref, ':')
	if i < 0 {
		return ContainerTarget{}, ErrInvalidContainerTarget
	}
	name, portStr := ref[:i], ref[i+1:]
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 || strconv.Itoa(port) != portStr || !containerNameRe.MatchString(name) {
		return ContainerTarget{}, ErrInvalidContainerTarget
	}
	return ContainerTarget{HostID: hostID, Container: name, Port: port}, nil
}

// SwarmTarget is a site upstream that is a Swarm service, reached through
// the agent tunnel of a node that runs one of its tasks. The service name
// survives a redeploy, which replaces the service's ID.
type SwarmTarget struct {
	Cluster string `json:"cluster_id"`
	Service string `json:"service"`
	Port    int    `json:"port"`
}

// swarmPrefix marks a Swarm target in the upstream column:
// swarm:<cluster id>/<service name>:<port>.
const swarmPrefix = "swarm:"

var (
	ErrInvalidSwarmTarget = errors.New("swarm target must be swarm:<cluster id>/<service name>:<port>")
	// ErrSwarmTargetOptions refuses balancing options next to a Swarm
	// target: the server picks the node per connection.
	ErrSwarmTargetOptions = errors.New("a Swarm service target can't have extra upstreams or a load-balancing policy; connections are spread across the service's nodes")
	clusterIDRe           = regexp.MustCompile(`^[a-z0-9]{1,64}$`)
)

// Upstream is the target's form in the upstream column.
func (t SwarmTarget) Upstream() string {
	return swarmPrefix + t.Cluster + "/" + t.Service + ":" + strconv.Itoa(t.Port)
}

// IsSwarmUpstream reports whether s uses the Swarm target form, valid or
// not.
func IsSwarmUpstream(s string) bool { return strings.HasPrefix(s, swarmPrefix) }

// ParseSwarmUpstream reads a Swarm target.
func ParseSwarmUpstream(s string) (SwarmTarget, error) {
	rest, ok := strings.CutPrefix(s, swarmPrefix)
	if !ok {
		return SwarmTarget{}, ErrInvalidSwarmTarget
	}
	cluster, ref, ok := strings.Cut(rest, "/")
	if !ok || !clusterIDRe.MatchString(cluster) {
		return SwarmTarget{}, ErrInvalidSwarmTarget
	}
	i := strings.LastIndexByte(ref, ':')
	if i < 0 {
		return SwarmTarget{}, ErrInvalidSwarmTarget
	}
	name, portStr := ref[:i], ref[i+1:]
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 || strconv.Itoa(port) != portStr || !containerNameRe.MatchString(name) {
		return SwarmTarget{}, ErrInvalidSwarmTarget
	}
	return SwarmTarget{Cluster: cluster, Service: name, Port: port}, nil
}

// checkSiteUpstream accepts what a site's main upstream may be: a dial
// address, a container target or a Swarm target.
func checkSiteUpstream(s string) error {
	switch {
	case IsContainerUpstream(s):
		_, err := ParseContainerUpstream(s)
		return err
	case IsSwarmUpstream(s):
		_, err := ParseSwarmUpstream(s)
		return err
	}
	return checkUpstream(s)
}

// checkTargetOptions refuses balancing options next to a Swarm target.
func checkTargetOptions(upstream string, o SiteOptions) error {
	if !IsSwarmUpstream(upstream) {
		return nil
	}
	if len(o.Routing.ExtraUpstreams) > 0 || o.Routing.LBPolicy != "" {
		return fmt.Errorf("%w: %w", ErrInvalidOptions, ErrSwarmTargetOptions)
	}
	return nil
}
