// Package tunnel is an experimental stream tunnel between the server and an
// agent: the agent's outbound WebSocket carries a stream multiplexer, and the
// server opens one stream per dial. Nothing in the shipped binaries imports it;
// it only runs when DOCKMESH_EXPERIMENTAL_TUNNEL=1.
package tunnel

import (
	"context"
	"log/slog"
	"math/rand/v2"
	"os"
	"time"
)

// Enabled reports whether the experimental tunnel may run.
func Enabled() bool { return os.Getenv("DOCKMESH_EXPERIMENTAL_TUNNEL") == "1" }

// runSlots keeps n tunnel connections up until ctx ends. Each slot reconnects
// on its own with jittered exponential backoff, so a server restart does not
// bring every agent back in the same instant.
func runSlots(ctx context.Context, n int, once func(context.Context, int) error) {
	n = max(n, 1)
	done := make(chan struct{}, n)
	for i := range n {
		go func() {
			defer func() { done <- struct{}{} }()
			backoff := 250 * time.Millisecond
			for ctx.Err() == nil {
				started := time.Now()
				err := once(ctx, i)
				if ctx.Err() != nil {
					return
				}
				if time.Since(started) > 10*time.Second {
					backoff = 250 * time.Millisecond
				}
				wait := backoff/2 + rand.N(backoff/2+1) //nolint:gosec // jitter, not a secret
				slog.Info("tunnel slot reconnecting", "slot", i, "err", err, "in", wait)
				select {
				case <-ctx.Done():
					return
				case <-time.After(wait):
				}
				backoff = min(backoff*2, 10*time.Second)
			}
		}()
	}
	for range n {
		<-done
	}
}
