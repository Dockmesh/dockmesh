package compose

import (
	"context"
	"slices"
	"sync"

	"github.com/moby/moby/api/types/container"
)

type keepReplicasCtxKey struct{}

// WithKeptReplicas makes a deploy keep the number of containers that run.
// An agent gets it with each request; the server looks it up by stack.
func WithKeptReplicas(ctx context.Context, keep bool) context.Context {
	return context.WithValue(ctx, keepReplicasCtxKey{}, keep)
}

var (
	replicasMu   sync.RWMutex
	replicasKept func(stack string) bool
	noteAdopted  func(stack string) error
)

// SetReplicaRecords registers the server's record of the stacks adopted
// from classic: kept answers whether a stack keeps its counts, and
// adopted records one the library just adopted.
func SetReplicaRecords(kept func(stack string) bool, adopted func(stack string) error) {
	replicasMu.Lock()
	replicasKept, noteAdopted = kept, adopted
	replicasMu.Unlock()
}

// KeepsReplicas reports whether a deploy of stack keeps the number of
// containers its services run: set on ctx, else the server's record.
func KeepsReplicas(ctx context.Context, stack string) bool {
	if keep, ok := ctx.Value(keepReplicasCtxKey{}).(bool); ok {
		return keep
	}
	replicasMu.RLock()
	fn := replicasKept
	replicasMu.RUnlock()
	return fn != nil && fn(stack)
}

// NoteAdopted records that the library takes over classic containers of
// stack. Without a registered record (on an agent) it does nothing; the
// server records the stack before it sends the deploy.
func NoteAdopted(stack string) error {
	replicasMu.RLock()
	fn := noteAdopted
	replicasMu.RUnlock()
	if fn == nil {
		return nil
	}
	return fn(stack)
}

// HasClassicContainers reports whether cs, a host's containers, hold
// containers of stack that the classic engine created.
func HasClassicContainers(cs []container.Summary, stack string) bool {
	return slices.ContainsFunc(cs, func(c container.Summary) bool {
		return c.Labels[LabelProject] == stack && !isHook(c) && notAdopted(c)
	})
}
