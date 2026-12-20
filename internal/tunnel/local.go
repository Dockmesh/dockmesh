package tunnel

import (
	"context"
	"net"
	"time"
)

// LocalSwarm dials the Swarm task containers on the server's own node with
// the agent's checks. The dial is not bound to docker_gwbridge: that needs
// CAP_NET_RAW, which the server's user lacks. The target address is still
// inside the gwbridge subnet and never one of the host's own addresses.
type LocalSwarm struct {
	auth Authorizer
}

// NewLocalSwarm serves the server's own node through r.
func NewLocalSwarm(r SwarmResolver) *LocalSwarm {
	return &LocalSwarm{auth: Authorizer{Swarm: r}}
}

// Dial opens a connection to port of one of t's tasks on this node.
func (l *LocalSwarm) Dial(ctx context.Context, t SwarmTarget, port int) (net.Conn, error) {
	actx, cancel := context.WithTimeout(ctx, 10*time.Second)
	target, err := l.auth.authorizeSwarm(actx, Route{Kind: RouteSwarmTask, Cluster: t.Cluster, Node: t.Node,
		Service: t.Service, Tasks: t.Tasks, Port: port}, time.Now())
	cancel()
	if err != nil {
		return nil, DialRefused{Reason: refusal(err)}
	}
	var d net.Dialer
	c, err := d.DialContext(ctx, "tcp", target.Addr)
	if err != nil || l.auth.allowLoopback {
		return c, err
	}
	// Without the device bind the routing table picks the way out. A
	// connection whose source is not the bridge's own address did not
	// leave through the bridge (it was removed between check and dial).
	if !onInterface(target.Bridge, c.LocalAddr()) {
		_ = c.Close()
		return nil, DialRefused{Reason: ErrNoContainerIP.Error()}
	}
	return c, nil
}

func onInterface(name string, local net.Addr) bool {
	ta, ok := local.(*net.TCPAddr)
	if !ok {
		return false
	}
	ifc, err := net.InterfaceByName(name)
	if err != nil {
		return false
	}
	addrs, err := ifc.Addrs()
	if err != nil {
		return false
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.Equal(ta.IP) {
			return true
		}
	}
	return false
}
