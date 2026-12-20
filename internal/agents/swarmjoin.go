package agents

import (
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// SwarmJoinWait is how long the server waits for a join frame. dockerd
// gives up waiting for a worker join after 20 s and keeps trying in the
// background; the agent bounds its own call below this.
const SwarmJoinWait = 75 * time.Second

// Swarm's default ports: 2377 for joins and Raft on managers, 7946 for
// the gossip between nodes (TCP and UDP), 4789 for the overlay data path
// (UDP).
const (
	SwarmManagerPort  = 2377
	SwarmGossipPort   = 7946
	SwarmDataPathPort = 4789
)

// MaxProbeTargets bounds one probe: two ports for each of up to seven
// managers, with room to spare.
const MaxProbeTargets = 16

// NetProbeTarget is one TCP address a probe connects to.
type NetProbeTarget struct {
	Addr string `json:"addr"`
	Port int    `json:"port"`
}

// NetProbeReq asks a host to open a TCP connection to each target and
// close it again. It is no port scanner: the agent takes IP literals only
// (no name lookups) and only Swarm's two TCP ports.
type NetProbeReq struct {
	Targets []NetProbeTarget `json:"targets"`
}

// NetProbeResult is the outcome for one target; Error is one of the
// ProbeErr* values when OK is false.
type NetProbeResult struct {
	Addr  string `json:"addr"`
	Port  int    `json:"port"`
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

// NetProbeResp lists one result per target, in the request's order.
type NetProbeResp struct {
	Results []NetProbeResult `json:"results"`
}

// The reasons a probe reports, so no dialer text from the agent host
// reaches a user.
const (
	ProbeErrTimeout     = "timeout"
	ProbeErrRefused     = "refused"
	ProbeErrUnreachable = "unreachable"
	ProbeErrFailed      = "failed"
)

// RoutableAddr reports an address another host can be reached at: not
// unspecified, loopback, link-local, multicast or zoned.
func RoutableAddr(a netip.Addr) bool {
	return a.IsValid() && a.Zone() == "" && !a.IsUnspecified() && !a.IsLoopback() &&
		!a.IsLinkLocalUnicast() && !a.IsMulticast() && !a.IsInterfaceLocalMulticast()
}

// ProbePortAllowed reports the TCP ports a probe may connect to.
func ProbePortAllowed(p int) bool { return p == SwarmManagerPort || p == SwarmGossipPort }

// Validate checks a probe. The server runs it before sending, the agent
// again before it dials.
func (r NetProbeReq) Validate() error {
	if len(r.Targets) == 0 || len(r.Targets) > MaxProbeTargets {
		return refuse("a probe takes 1 to %d targets", MaxProbeTargets)
	}
	for _, t := range r.Targets {
		a, err := netip.ParseAddr(t.Addr)
		if err != nil || !RoutableAddr(a) {
			return refuse("probe target %q is not an IP address", t.Addr)
		}
		if !ProbePortAllowed(t.Port) {
			return refuse("probe port %d is not a Swarm port", t.Port)
		}
	}
	return nil
}

// SanitizeProbe keeps the results that match a target of req, in req's
// order; a target without a valid answer counts as failed.
func SanitizeProbe(req NetProbeReq, resp NetProbeResp) NetProbeResp {
	got := map[string]NetProbeResult{}
	for _, r := range resp.Results {
		got[r.Addr+"|"+strconv.Itoa(r.Port)] = r
	}
	out := NetProbeResp{Results: make([]NetProbeResult, 0, len(req.Targets))}
	for _, t := range req.Targets {
		r, ok := got[t.Addr+"|"+strconv.Itoa(t.Port)]
		res := NetProbeResult{Addr: t.Addr, Port: t.Port, OK: ok && r.OK}
		if !res.OK {
			res.Error = ProbeErrFailed
			switch r.Error {
			case ProbeErrTimeout, ProbeErrRefused, ProbeErrUnreachable:
				res.Error = r.Error
			}
		}
		out.Results = append(out.Results, res)
	}
	return out
}

// joinTokenPattern is the form swarmkit gives join tokens:
// SWMTKN-1-<CA digest>-<secret>, both base 36.
var joinTokenPattern = regexp.MustCompile(`^SWMTKN-1-[0-9a-z]{1,100}-[0-9a-z]{1,100}$`)

// ValidJoinToken reports whether s looks like a Swarm join token.
func ValidJoinToken(s string) bool { return joinTokenPattern.MatchString(s) }

var anyJoinToken = regexp.MustCompile(`SWMTKN-[0-9A-Za-z-]*`)

// ScrubJoinToken replaces anything shaped like a join token in s, so an
// error text that quotes one never reaches a log, audit entry or user.
func ScrubJoinToken(s string) string {
	return anyJoinToken.ReplaceAllString(s, "[join token]")
}

// SwarmJoinTokenResp carries the worker join token read on a manager. It
// lives only in the memory of the request that asked for it: never
// stored, logged, audited or sent to a browser.
type SwarmJoinTokenResp struct {
	Token string `json:"token"`
}

// SwarmJoinReq makes a host outside any Swarm join one as a worker.
// RemoteAddrs are manager address:port pairs the server took from a
// manager's node list.
type SwarmJoinReq struct {
	Token         string   `json:"token"`
	RemoteAddrs   []string `json:"remote_addrs"`
	AdvertiseAddr string   `json:"advertise_addr,omitempty"`
	DataPathAddr  string   `json:"data_path_addr,omitempty"`
}

// SwarmJoinResp is the host's Swarm state after the join. Pending is set
// when dockerd stopped waiting while the join goes on in the background.
type SwarmJoinResp struct {
	NodeID    string `json:"node_id"`
	NodeState string `json:"node_state"`
	Pending   bool   `json:"pending,omitempty"`
}

// MaxJoinRemotes bounds the manager addresses of one join.
const MaxJoinRemotes = 7

// ErrAdvertiseAddr is the code of a join that failed because dockerd
// could not pick an address to advertise; the user then sets one.
const ErrAdvertiseAddr = "advertise address needed"

var ifaceName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,14}$`)

// ValidJoinAddr reports whether s is what docker swarm join takes for
// --advertise-addr or --data-path-addr: an IP address, an IP with a port,
// or a network interface name. Empty means "let Docker choose".
func ValidJoinAddr(s string, withPort bool) bool {
	if s == "" {
		return true
	}
	if _, err := netip.ParseAddr(s); err == nil {
		return !strings.Contains(s, "%")
	}
	if withPort {
		if ap, err := netip.ParseAddrPort(s); err == nil {
			return ap.Port() != 0 && ap.Addr().Zone() == ""
		}
	}
	return ifaceName.MatchString(s)
}

// Validate checks a join. The server runs it before sending, the agent
// again before it touches the daemon.
func (r SwarmJoinReq) Validate() error {
	if !ValidJoinToken(r.Token) {
		return refuse("the join token is not a Swarm join token")
	}
	if len(r.RemoteAddrs) == 0 || len(r.RemoteAddrs) > MaxJoinRemotes {
		return refuse("a join takes 1 to %d manager addresses", MaxJoinRemotes)
	}
	for _, a := range r.RemoteAddrs {
		ap, err := netip.ParseAddrPort(a)
		if err != nil || ap.Port() == 0 || !RoutableAddr(ap.Addr()) {
			return refuse("manager address %q is not an IP address with a port", a)
		}
	}
	if !ValidJoinAddr(r.AdvertiseAddr, true) {
		return refuse("invalid advertise address: an IP address, IP:port or interface name")
	}
	if !ValidJoinAddr(r.DataPathAddr, false) {
		return refuse("invalid data path address: an IP address or interface name")
	}
	return nil
}

// maxAgentText bounds error text an agent sends that reaches a user.
const maxAgentText = 300

// AgentText makes error text from an agent fit to show: join tokens
// scrubbed, control characters dropped, at most maxAgentText bytes.
func AgentText(s string) string {
	s = ScrubJoinToken(s)
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s)
	if len(s) > maxAgentText {
		s = strings.ToValidUTF8(s[:maxAgentText], "") + "…"
	}
	return s
}

// SanitizeNodeID returns s when it looks like a Swarm node id, else "".
func SanitizeNodeID(s string) string { return token(s, 64, "") }

// SanitizeNodeState returns s when it is one of dockerd's local node
// states, else "".
func SanitizeNodeState(s string) string {
	if swarmNodeStates[s] {
		return s
	}
	return ""
}
