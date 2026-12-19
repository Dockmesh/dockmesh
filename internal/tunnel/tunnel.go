// Package tunnel carries TCP streams from the server to containers on agent
// hosts. The agent keeps a small pool of outbound WebSockets to the server's
// agent listener, each running a yamux session; the server opens one stream
// per connection it forwards, and the agent dials the target only when a
// server-signed route names it and the target passes the agent's own checks.
package tunnel

import (
	"context"
	"log/slog"
	"math/rand/v2"
	"time"
)

// Tuning from the transport measurements: a pool of four keeps a large
// download from starving small requests on a home uplink, a 4 MiB window
// allows ~300 Mbit/s per stream at 100 ms RTT, and a 128 KiB not-sent
// low-water mark keeps one stream from queueing megabytes ahead of others.
const (
	PoolSize     = 4
	Window       = 4 << 20
	NotSentLowat = 128 << 10
)

// Path is the agent listener path the tunnel connections upgrade on.
const Path = "/tunnel"

// MaxStreamsPerSession bounds the streams one tunnel connection carries.
const MaxStreamsPerSession = 512

// IdleTimeout ends a forwarded connection that moved no byte in either
// direction for this long.
const IdleTimeout = time.Hour

// runSlots keeps n connections up until ctx ends. Each slot reconnects on its
// own with jittered exponential backoff, so a server restart does not bring
// every agent back in the same instant.
func runSlots(ctx context.Context, n int, once func(context.Context, int) error) {
	n = max(n, 1)
	done := make(chan struct{}, n)
	for i := range n {
		go func() {
			defer func() { done <- struct{}{} }()
			backoff := time.Second
			for ctx.Err() == nil {
				started := time.Now()
				err := once(ctx, i)
				if ctx.Err() != nil {
					return
				}
				if time.Since(started) > 30*time.Second {
					backoff = time.Second
				}
				wait := backoff/2 + rand.N(backoff/2+1) //nolint:gosec // jitter, not a secret
				slog.Debug("tunnel connection retry", "slot", i, "err", err, "in", wait)
				select {
				case <-ctx.Done():
					return
				case <-time.After(wait):
				}
				backoff = min(backoff*2, time.Minute)
			}
		}()
	}
	for range n {
		<-done
	}
}
