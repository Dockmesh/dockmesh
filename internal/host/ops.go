package host

import (
	"context"
	"fmt"
)

// OpRecorder records operations that replace a stack's containers, from
// their start until they succeed, so a half-finished one is found after an
// error, a dropped agent or a server crash.
type OpRecorder interface {
	Begin(ctx context.Context, hostID, stack, op string) (end func(error))
	Clear(ctx context.Context, hostID, stack string) error
}

// SetOpRecorder makes the hosts record their deploys, scales and rolling
// updates.
func (r *Registry) SetOpRecorder(o OpRecorder) {
	r.ops = o
	if r.local != nil {
		r.local.ops = o
	}
}

func beginOp(ctx context.Context, ops OpRecorder, hostID, stack, op string) func(error) {
	if ops == nil {
		return func(error) {}
	}
	return ops.Begin(ctx, hostID, stack, op)
}

// EndOnPanic, deferred right after a Begin, ends the record of an
// operation that panics with the panic, so it doesn't show as running.
func EndOnPanic(end func(error)) {
	if p := recover(); p != nil {
		end(fmt.Errorf("panic: %v", p))
		panic(p)
	}
}

func clearOps(ctx context.Context, ops OpRecorder, hostID, stack string) {
	if ops != nil {
		_ = ops.Clear(context.WithoutCancel(ctx), hostID, stack)
	}
}
