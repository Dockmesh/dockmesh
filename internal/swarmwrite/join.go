package swarmwrite

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"

	"github.com/dockmesh/dockmesh/internal/agents"
)

// JoinTokenAPI is the part of the Docker client the token read uses.
type JoinTokenAPI interface {
	infoAPI
	SwarmInspect(ctx context.Context, options client.SwarmInspectOptions) (client.SwarmInspectResult, error)
}

// JoinAPI is the part of the Docker client a join uses.
type JoinAPI interface {
	infoAPI
	SwarmJoin(ctx context.Context, options client.SwarmJoinOptions) (client.SwarmJoinResult, error)
}

// joinTimeout stays below agents.SwarmJoinWait, so the server gets the
// agent's answer rather than its own timeout.
const joinTimeout = 60 * time.Second

// JoinToken reads the worker join token on a manager. Only the worker
// token leaves the daemon; the manager token is never read out of the
// inspect result.
func JoinToken(ctx context.Context, cli JoinTokenAPI) (agents.SwarmJoinTokenResp, error) {
	ctx, cancel := context.WithTimeout(ctx, nodeTimeout)
	defer cancel()
	if err := requireManager(ctx, cli); err != nil {
		return agents.SwarmJoinTokenResp{}, err
	}
	res, err := cli.SwarmInspect(ctx, client.SwarmInspectOptions{})
	if err != nil {
		return agents.SwarmJoinTokenResp{}, fmt.Errorf("inspect swarm: %s", agents.ScrubJoinToken(err.Error()))
	}
	tok := res.Swarm.JoinTokens.Worker
	if !agents.ValidJoinToken(tok) {
		return agents.SwarmJoinTokenResp{}, errors.New("the manager reports no worker join token")
	}
	return agents.SwarmJoinTokenResp{Token: tok}, nil
}

// Join makes this host a worker of the Swarm the token belongs to. A host
// that is in any Swarm state but inactive is refused, so a join never
// moves a node from one Swarm to another.
func Join(ctx context.Context, cli JoinAPI, req agents.SwarmJoinReq) (agents.SwarmJoinResp, error) {
	ctx, cancel := context.WithTimeout(ctx, joinTimeout)
	defer cancel()
	if err := req.Validate(); err != nil {
		return agents.SwarmJoinResp{}, err
	}
	info, err := cli.Info(ctx, client.InfoOptions{})
	if err != nil {
		return agents.SwarmJoinResp{}, fmt.Errorf("read swarm state: %w", err)
	}
	if st := info.Info.Swarm.LocalNodeState; st != swarm.LocalNodeStateInactive {
		return agents.SwarmJoinResp{}, fmt.Errorf("%w: this host is not outside a Swarm (state %s)", agents.ErrSwarmWriteRefused, st)
	}
	if !strings.EqualFold(info.Info.OSType, "linux") {
		return agents.SwarmJoinResp{}, fmt.Errorf("%w: only Linux hosts can join", agents.ErrSwarmWriteRefused)
	}
	_, err = cli.SwarmJoin(ctx, client.SwarmJoinOptions{
		ListenAddr:    "0.0.0.0:2377",
		AdvertiseAddr: req.AdvertiseAddr,
		DataPathAddr:  req.DataPathAddr,
		RemoteAddrs:   req.RemoteAddrs,
		JoinToken:     req.Token,
	})
	pending := false
	if err != nil {
		msg := agents.ScrubJoinToken(err.Error())
		switch {
		case strings.Contains(msg, "Timeout was reached before node joined"):
			pending = true
		case strings.Contains(msg, "could not choose an IP address") || strings.Contains(msg, "address to advertise"):
			return agents.SwarmJoinResp{}, fmt.Errorf("%w: %s: %s", agents.ErrSwarmWriteRefused, agents.ErrAdvertiseAddr, msg)
		default:
			return agents.SwarmJoinResp{}, fmt.Errorf("join swarm: %s", msg)
		}
	}
	after, err := cli.Info(context.WithoutCancel(ctx), client.InfoOptions{})
	if err != nil {
		return agents.SwarmJoinResp{Pending: pending}, fmt.Errorf("read swarm state after the join: %w", err)
	}
	sw := after.Info.Swarm
	resp := agents.SwarmJoinResp{NodeID: sw.NodeID, NodeState: string(sw.LocalNodeState), Pending: pending}
	if sw.ControlAvailable {
		return resp, fmt.Errorf("%w: the host joined as a manager; the token was not a worker token", agents.ErrSwarmWriteRefused)
	}
	return resp, nil
}

// probeTimeout is the wait for one TCP connect.
const probeTimeout = 3 * time.Second

// probeDial connects to one probe target; tests replace it.
var probeDial = func(ctx context.Context, addr string) (net.Conn, error) {
	d := net.Dialer{Timeout: probeTimeout}
	return d.DialContext(ctx, "tcp", addr)
}

// Probe opens and closes a TCP connection to each target at once and
// reports per target whether that worked.
func Probe(ctx context.Context, req agents.NetProbeReq) (agents.NetProbeResp, error) {
	if err := req.Validate(); err != nil {
		return agents.NetProbeResp{}, err
	}
	out := agents.NetProbeResp{Results: make([]agents.NetProbeResult, len(req.Targets))}
	var wg sync.WaitGroup
	for i, t := range req.Targets {
		wg.Add(1)
		go func() {
			defer wg.Done()
			addr := netip.AddrPortFrom(netip.MustParseAddr(t.Addr), uint16(t.Port)) //nolint:gosec // G115: Validate allows two ports only
			res := agents.NetProbeResult{Addr: t.Addr, Port: t.Port}
			conn, err := probeDial(ctx, addr.String())
			if err == nil {
				res.OK = true
				_ = conn.Close()
			} else {
				res.Error = probeError(err)
			}
			out.Results[i] = res
		}()
	}
	wg.Wait()
	return out, nil
}

func probeError(err error) string {
	var ne net.Error
	switch {
	case errors.Is(err, syscall.ECONNREFUSED):
		return agents.ProbeErrRefused
	case errors.Is(err, syscall.EHOSTUNREACH) || errors.Is(err, syscall.ENETUNREACH):
		return agents.ProbeErrUnreachable
	case errors.Is(err, context.DeadlineExceeded) || errors.As(err, &ne) && ne.Timeout():
		return agents.ProbeErrTimeout
	}
	return agents.ProbeErrFailed
}
