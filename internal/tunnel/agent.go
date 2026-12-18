package tunnel

import (
	"context"
	"crypto/tls"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"time"

	"github.com/gorilla/websocket"
)

// Agent keeps Conns tunnel connections to the server and serves dial
// requests that the Authorizer allows.
type Agent struct {
	URL    string
	Header http.Header
	TLS    *tls.Config
	Mux    MuxConfig
	Conns  int
	Auth   *Authorizer
	// NotSentLowat sets TCP_NOTSENT_LOWAT on the tunnel socket when > 0, so
	// the kernel does not queue megabytes of one stream ahead of the others.
	NotSentLowat int
	// Congestion sets the tunnel socket's congestion control (e.g. "bbr").
	Congestion string
}

// Run blocks until ctx ends, reconnecting every pool slot on its own.
func (a *Agent) Run(ctx context.Context) {
	n := max(a.Conns, 1)
	done := make(chan struct{}, n)
	for i := range n {
		go func() {
			a.slot(ctx, i)
			done <- struct{}{}
		}()
	}
	for range n {
		<-done
	}
}

func (a *Agent) slot(ctx context.Context, i int) {
	backoff := 250 * time.Millisecond
	for ctx.Err() == nil {
		started := time.Now()
		err := a.once(ctx)
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) > 10*time.Second {
			backoff = 250 * time.Millisecond
		}
		wait := backoff/2 + rand.N(backoff/2+1) //nolint:gosec // jitter
		slog.Info("tunnel slot reconnecting", "slot", i, "err", err, "in", wait)
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		backoff = min(backoff*2, 10*time.Second)
	}
}

func (a *Agent) once(ctx context.Context) error {
	d := websocket.Dialer{
		TLSClientConfig:  a.TLS,
		HandshakeTimeout: 10 * time.Second,
		ReadBufferSize:   64 << 10,
		WriteBufferSize:  64 << 10,
		NetDialContext:   (&net.Dialer{Control: SocketControl(a.NotSentLowat, a.Congestion)}).DialContext,
	}
	ws, resp, err := d.DialContext(ctx, a.URL, a.Header)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		return err
	}
	sess, err := NewSession(NewWSConn(ws), a.Mux, false)
	if err != nil {
		_ = ws.Close()
		return err
	}
	stop := context.AfterFunc(ctx, func() { _ = sess.Close() })
	defer stop()
	defer sess.Close()
	for {
		st, err := sess.Accept()
		if err != nil {
			return err
		}
		go a.serve(ctx, st)
	}
}

func (a *Agent) serve(ctx context.Context, st net.Conn) {
	_ = st.SetDeadline(time.Now().Add(10 * time.Second))
	token, err := readRequest(st)
	if err != nil {
		_ = st.Close()
		return
	}
	network, addr, err := a.Auth.Authorize(ctx, token)
	if err != nil {
		slog.Warn("tunnel dial refused", "err", err)
		_ = writeReply(st, refusal(err))
		_ = st.Close()
		return
	}
	dctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	var nd net.Dialer
	target, err := nd.DialContext(dctx, network, addr)
	cancel()
	if err != nil {
		_ = writeReply(st, "dial failed")
		_ = st.Close()
		return
	}
	if err := writeReply(st, ""); err != nil {
		_ = target.Close()
		_ = st.Close()
		return
	}
	_ = st.SetDeadline(time.Time{})
	Splice(st, target)
}
