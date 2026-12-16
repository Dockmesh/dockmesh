package host

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/compose"
)

// InterruptedHook is told about redeploys a crash interrupted and what
// became of their containers.
type InterruptedHook func(ctx context.Context, hostID, hostName, stack string, swaps []compose.InterruptedSwap)

// SetOnInterrupted installs the hook for interrupted redeploys, found by
// ResolveInterrupted or before the next deploy, scale or rolling update.
func (r *Registry) SetOnInterrupted(f InterruptedHook) {
	r.onInterrupted = f
	r.local.onInterrupted = f
}

// swapResolver is a host that can resolve interrupted redeploys.
type swapResolver interface {
	Host
	resolveInterrupted(ctx context.Context, stack string)
}

// ResolveInterrupted resolves the interrupted redeploys of every stack on
// host id. lock takes a stack's lock; a busy stack is left to whoever
// holds it, since a deploy does the same first.
func (r *Registry) ResolveInterrupted(ctx context.Context, id string, lock func(stack string) (release func(), err error)) error {
	picked, err := r.Pick(id)
	if err != nil {
		return err
	}
	h, ok := picked.(swapResolver)
	if !ok {
		return nil
	}
	containers, err := h.ListContainers(ctx, true)
	if err != nil {
		return err
	}
	done := map[string]bool{}
	for _, c := range containers {
		stack := c.Labels[compose.LabelProject]
		if stack == "" || done[stack] || !compose.Interrupted(c) {
			continue
		}
		done[stack] = true
		release, err := lock(stack)
		if err != nil {
			slog.Info("interrupted redeploy left to the running operation", "host", h.Name(), "stack", stack, "err", err)
			continue
		}
		h.resolveInterrupted(ctx, stack)
		release()
	}
	return nil
}

func (h *LocalHost) resolveInterrupted(ctx context.Context, stack string) {
	swaps, err := h.newComposeSvc().ResolveInterrupted(ctx, stack)
	reportInterrupted(ctx, h, stack, swaps, err, h.onInterrupted)
}

func (h *RemoteHost) resolveInterrupted(ctx context.Context, stack string) {
	ag, err := h.live()
	if err != nil || !ag.Hello.Has(agents.CapInterruptedSwaps) {
		return
	}
	var swaps []compose.InterruptedSwap
	data, err := h.request(ctx, agents.FrameReqStackResolveInterrupted, agents.StackNameReq{Name: stack})
	if err == nil {
		if err = json.Unmarshal(data, &swaps); err != nil {
			err = fmt.Errorf("decode interrupted swaps: %w", err)
		}
	}
	reportInterrupted(ctx, h, stack, swaps, err, h.onInterrupted)
}

func reportInterrupted(ctx context.Context, h Host, stack string, swaps []compose.InterruptedSwap, err error, hook InterruptedHook) {
	if err != nil {
		slog.Warn("resolve interrupted redeploy", "host", h.Name(), "stack", stack, "err", err)
	}
	for _, s := range swaps {
		slog.Warn("interrupted redeploy", "host", h.Name(), "stack", stack, "service", s.Service,
			"container", s.Container, "outcome", s.Outcome, "err", s.Error)
	}
	if len(swaps) > 0 && hook != nil {
		hook(ctx, h.ID(), h.Name(), stack, swaps)
	}
}
