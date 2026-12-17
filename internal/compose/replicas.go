package compose

import (
	"context"
	"sync"
)

// A stack adopted from the classic engine keeps the number of containers
// its services run until someone lets it follow the file; every other
// stack on the compose engine follows scale and deploy.replicas like
// docker compose.

type keepReplicasCtxKey struct{}

// WithKeptReplicas makes a deploy keep the number of containers that run.
// An agent gets it with each request; the server looks it up by stack.
func WithKeptReplicas(ctx context.Context, keep bool) context.Context {
	return context.WithValue(ctx, keepReplicasCtxKey{}, keep)
}

var (
	replicasMu   sync.RWMutex
	replicasKept func(stack string) bool
	adopted      func(stack string)
)

// SetReplicaRecords registers the server's record of the stacks adopted
// from classic: kept answers whether a stack keeps its counts, and
// noteAdopted records one the library just adopted.
func SetReplicaRecords(kept func(stack string) bool, noteAdopted func(stack string)) {
	replicasMu.Lock()
	replicasKept, adopted = kept, noteAdopted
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

// NoteAdopted records that the library took over classic containers of
// stack. Without a registered record (on an agent) the deploy result
// carries it to the server.
func NoteAdopted(stack string) {
	replicasMu.RLock()
	fn := adopted
	replicasMu.RUnlock()
	if fn != nil {
		fn(stack)
	}
}
