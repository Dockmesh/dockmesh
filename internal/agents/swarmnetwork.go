package agents

import (
	"maps"
	"net/netip"
	"slices"
	"strconv"
	"strings"
)

// LabelDockmeshNetwork marks an overlay network created on a cluster's
// network page; the value is the id of the user who created it. It is a
// marker, not a permission.
const LabelDockmeshNetwork = "dockmesh.network"

// Bounds for the labels of a network create.
const (
	MaxNetworkLabels      = 32
	maxNetworkLabelKey    = 128
	maxNetworkLabelValue  = 256
	minOverlayPrefixBits  = 8
	maxOverlayPrefixBits  = 29
	maxNetworkMarkerValue = 64
)

// reservedNetworkNames are Docker's own networks; a Swarm network of the
// same name would shadow them in compose files and the CLI.
var reservedNetworkNames = map[string]bool{
	"ingress": true, "docker_gwbridge": true, "bridge": true, "host": true, "none": true, "default": true,
}

// SwarmNetworkCreateReq creates one overlay network through a manager. The
// agent builds the daemon request from these fields only, so nothing else
// (driver, scope, config-from, ingress) can be asked for.
type SwarmNetworkCreateReq struct {
	Name       string            `json:"name"`
	Attachable bool              `json:"attachable,omitempty"`
	Internal   bool              `json:"internal,omitempty"`
	Encrypted  bool              `json:"encrypted,omitempty"`
	Subnet     string            `json:"subnet,omitempty"`
	Gateway    string            `json:"gateway,omitempty"`
	Labels     map[string]string `json:"labels"`
}

// SwarmNetworkCreateResp names the network that was created.
type SwarmNetworkCreateResp struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// SwarmNetworkRemoveReq removes one overlay network. Name must be the
// network's current name, so an id the server resolved earlier can't
// remove a different network.
type SwarmNetworkRemoveReq struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// SwarmNetworkRemoveResp names the network that was removed.
type SwarmNetworkRemoveResp struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// ReservedNetworkName reports a name a cluster network can't take:
// Docker's own networks and the dockmesh prefix.
func ReservedNetworkName(name string) bool {
	lower := strings.ToLower(name)
	return reservedNetworkNames[lower] || strings.HasPrefix(lower, "dockmesh")
}

// Validate checks a network create. The server runs it before sending, the
// agent again before it touches the daemon.
func (r SwarmNetworkCreateReq) Validate() error {
	if !swarmObjName.MatchString(r.Name) {
		return refuse("invalid network name: letters, digits, '.', '_' and '-', up to 128 characters, starting with a letter or digit")
	}
	if ReservedNetworkName(r.Name) {
		return refuse("network name %s is reserved", r.Name)
	}
	if len(r.Labels) > MaxNetworkLabels {
		return refuse("at most %d labels", MaxNetworkLabels)
	}
	for k, v := range r.Labels {
		if k == "" || len(k) > maxNetworkLabelKey || len(v) > maxNetworkLabelValue || strings.ContainsAny(k, "= \t\r\n") {
			return refuse("invalid label %q", k)
		}
		if k == LabelDockmeshNetwork {
			continue
		}
		if strings.HasPrefix(k, "dockmesh.") || strings.HasPrefix(k, "com.docker.") {
			return refuse("label %s is reserved", k)
		}
	}
	if m := r.Labels[LabelDockmeshNetwork]; m == "" || len(m) > maxNetworkMarkerValue {
		return refuse("network lacks the %s label", LabelDockmeshNetwork)
	}
	_, _, err := r.IPAM()
	return err
}

// IPAM parses Subnet and Gateway; both are zero when no subnet is set, so
// Docker picks one from its pool.
func (r SwarmNetworkCreateReq) IPAM() (netip.Prefix, netip.Addr, error) {
	if r.Subnet == "" {
		if r.Gateway != "" {
			return netip.Prefix{}, netip.Addr{}, refuse("a gateway needs a subnet")
		}
		return netip.Prefix{}, netip.Addr{}, nil
	}
	p, err := netip.ParsePrefix(r.Subnet)
	if err != nil || !p.Addr().Is4() {
		return netip.Prefix{}, netip.Addr{}, refuse("subnet must be an IPv4 network in CIDR form, e.g. 10.20.0.0/24")
	}
	if p != p.Masked() {
		return netip.Prefix{}, netip.Addr{}, refuse("subnet %s has host bits set; use %s", r.Subnet, p.Masked())
	}
	if p.Bits() < minOverlayPrefixBits || p.Bits() > maxOverlayPrefixBits {
		return netip.Prefix{}, netip.Addr{}, refuse("subnet prefix must be between /%d and /%d", minOverlayPrefixBits, maxOverlayPrefixBits)
	}
	if r.Gateway == "" {
		return p, netip.Addr{}, nil
	}
	gw, err := netip.ParseAddr(r.Gateway)
	if err != nil || !gw.Is4() || !p.Contains(gw) {
		return netip.Prefix{}, netip.Addr{}, refuse("gateway must be an address inside %s", p)
	}
	if gw == p.Addr() || gw == lastAddr(p) {
		return netip.Prefix{}, netip.Addr{}, refuse("gateway can't be the network or broadcast address of %s", p)
	}
	return p, gw, nil
}

// networkLabels bounds the labels of a listed network to what a create
// may set.
func networkLabels(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	keys := slices.Sorted(maps.Keys(in))
	out := make(map[string]string, min(len(keys), MaxNetworkLabels))
	for _, k := range keys {
		if len(out) == MaxNetworkLabels {
			break
		}
		if kk := text(k, maxNetworkLabelKey); kk != "" {
			out[kk] = text(in[k], maxNetworkLabelValue)
		}
	}
	return out
}

func lastAddr(p netip.Prefix) netip.Addr {
	b := p.Addr().As4()
	host := uint32(1)<<(32-p.Bits()) - 1
	v := uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
	v |= host
	return netip.AddrFrom4([4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)})
}

// Validate checks a network remove: a full network id and a name.
func (r SwarmNetworkRemoveReq) Validate() error {
	if len(r.ID) != 25 && len(r.ID) != 64 || token(r.ID, 64, "") == "" {
		return refuse("invalid network id")
	}
	if !swarmObjName.MatchString(r.Name) {
		return refuse("invalid network name")
	}
	return nil
}

// EncryptionSafeEngine reports whether a Docker engine version has the
// 2023 fix for encrypted overlay networks (23.0.3 and 20.10.24): older
// engines could send encrypted overlay traffic unencrypted. An unknown
// version is not safe.
func EncryptionSafeEngine(version string) bool {
	v, _, _ := strings.Cut(strings.TrimPrefix(version, "v"), "-")
	v, _, _ = strings.Cut(v, "+")
	parts := strings.Split(v, ".")
	if len(parts) < 3 {
		return false
	}
	nums := make([]int, 3)
	for i := range 3 {
		n, err := strconv.Atoi(parts[i])
		if err != nil || n < 0 {
			return false
		}
		nums[i] = n
	}
	major, minor, patch := nums[0], nums[1], nums[2]
	switch {
	case major >= 24:
		return true
	case major == 23:
		return minor > 0 || patch >= 3
	case major == 20 && minor == 10:
		return patch >= 24
	}
	return false
}

// SanitizeObjectID returns id when it looks like a Docker or Swarm object
// id, else "".
func SanitizeObjectID(id string) string { return token(id, 64, "") }
