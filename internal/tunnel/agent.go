package tunnel

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

// CongestionHeader carries the congestion control of the agent's tunnel
// socket, so the server can tell admins when a host runs without BBR.
const CongestionHeader = "X-Dockmesh-Tunnel-Cc"

// Agent keeps PoolSize tunnel connections to the server and serves the
// dials the Authorizer allows.
type Agent struct {
	// URL is the wss:// address of the server's tunnel path.
	URL string
	// TLS must present the agent's client certificate: the server takes
	// the agent's identity from it.
	TLS  *tls.Config
	Auth *Authorizer
}

// Run blocks until ctx ends, reconnecting every pool slot on its own.
func (a *Agent) Run(ctx context.Context) {
	runSlots(ctx, PoolSize, a.once)
}

func (a *Agent) once(ctx context.Context) error {
	d := websocket.Dialer{
		TLSClientConfig:  a.TLS,
		HandshakeTimeout: 15 * time.Second,
		ReadBufferSize:   64 << 10,
		WriteBufferSize:  64 << 10,
		NetDialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			c, err := (&net.Dialer{Timeout: 15 * time.Second}).DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			tune(c)
			return c, nil
		},
	}
	h := http.Header{CongestionHeader: []string{Congestion()}}
	ws, resp, err := d.DialContext(ctx, a.URL, h)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		if resp != nil {
			return fmt.Errorf("tunnel connect: %s", resp.Status)
		}
		return err
	}
	sess, err := newSession(newWSConn(ws), false)
	if err != nil {
		_ = ws.Close()
		return err
	}
	stop := context.AfterFunc(ctx, func() { _ = sess.Close() })
	defer stop()
	defer sess.Close()
	var open atomic.Int32
	for {
		st, err := sess.Accept()
		if err != nil {
			return err
		}
		if open.Add(1) > MaxStreamsPerSession {
			open.Add(-1)
			_ = st.Close()
			continue
		}
		go func() {
			defer open.Add(-1)
			a.serve(ctx, st)
		}()
	}
}

func (a *Agent) serve(ctx context.Context, st net.Conn) {
	_ = st.SetDeadline(time.Now().Add(15 * time.Second))
	token, err := readRequest(st)
	if err != nil {
		_ = st.Close()
		return
	}
	actx, cancel := context.WithTimeout(ctx, 10*time.Second)
	t, err := a.Auth.Authorize(actx, token)
	cancel()
	if err != nil {
		slog.Warn("tunnel dial refused", "err", err)
		_ = writeReply(st, refusal(err))
		_ = st.Close()
		return
	}
	dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	nd := net.Dialer{Control: bindTo(t.Bridge)}
	if a.Auth.allowLoopback {
		nd.Control = nil
	}
	target, err := nd.DialContext(dctx, "tcp", t.Addr)
	cancel()
	if err != nil {
		_ = writeReply(st, "connection to the container failed")
		_ = st.Close()
		return
	}
	if err := writeReply(st, ""); err != nil {
		_ = target.Close()
		_ = st.Close()
		return
	}
	_ = st.SetDeadline(time.Time{})
	Splice(st, target, IdleTimeout)
}

// refusal turns an authorizer error into the reason the server shows; any
// other error (a failed Docker inspect) reads "container not found".
func refusal(err error) string {
	for _, known := range []error{ErrRouteSignature, ErrRouteExpired, ErrRouteAgent, ErrRouteReplayed, ErrReplayFull,
		ErrBadContainerRef, ErrNotRunning, ErrPortNotExposed, ErrHostNetwork, ErrNoContainerIP, ErrNotOptedIn, ErrNoResolver,
		ErrRouteKind, ErrBadSwarmTask, ErrNoSwarm, ErrNotService} {
		if errors.Is(err, known) {
			return known.Error()
		}
	}
	return "container not found"
}
