package host

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"unicode"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

// InterruptedHook is told what became of the redeploys of a stack that a
// crash interrupted; swaps is empty when there were none.
type InterruptedHook func(ctx context.Context, hostID, hostName, stack string, swaps []compose.InterruptedSwap)

// SetOnInterrupted installs the hook. It runs after every successful look
// at a stack: from ResolveInterrupted and before a deploy, scale or rolling
// update.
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
// host id. also names stacks to look at in any case. lock takes a stack's
// lock or refuses the stack, which is then skipped until the next call.
func (r *Registry) ResolveInterrupted(ctx context.Context, id string, also []string, lock func(stack string) (release func(), err error)) error {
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
	for _, c := range containers {
		if compose.Interrupted(c) {
			also = append(also, c.Labels[compose.LabelProject])
		}
	}
	slices.Sort(also)
	for _, stack := range slices.Compact(also) {
		if stacks.ValidateName(stack) != nil {
			continue
		}
		release, err := lock(stack)
		if err != nil {
			slog.Debug("interrupted redeploy skipped", "host", h.Name(), "stack", stack, "err", err)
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
	reportInterrupted(ctx, h, stack, cleanSwaps(swaps), err, h.onInterrupted)
}

const (
	maxAgentSwaps    = 20
	maxAgentSwapText = 512
)

// cleanSwaps bounds what an agent can put into the notice and the audit
// log.
func cleanSwaps(in []compose.InterruptedSwap) []compose.InterruptedSwap {
	out := in[:min(len(in), maxAgentSwaps)]
	for i := range out {
		s := &out[i]
		if s.Outcome != compose.SwapFinished && s.Outcome != compose.SwapUndone && s.Outcome != compose.SwapSkipped {
			s.Outcome = ""
			s.Error = cmp.Or(s.Error, "unknown outcome")
		}
		s.Service, s.Container, s.Error = oneLine(s.Service), oneLine(s.Container), oneLine(s.Error)
	}
	return out
}

func oneLine(s string) string {
	if len(s) > maxAgentSwapText {
		s = s[:maxAgentSwapText] + "…"
	}
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(s, ""))
}

func reportInterrupted(ctx context.Context, h Host, stack string, swaps []compose.InterruptedSwap, err error, hook InterruptedHook) {
	if err != nil {
		slog.Warn("resolve interrupted redeploy", "host", h.Name(), "stack", stack, "err", err)
		return
	}
	for _, s := range swaps {
		// Every look at the stack finds the other ones again.
		level := slog.LevelDebug
		if s.Outcome == compose.SwapFinished || s.Outcome == compose.SwapUndone {
			level = slog.LevelWarn
		}
		slog.Log(ctx, level, "interrupted redeploy", "host", h.Name(), "stack", stack, "service", s.Service,
			"container", s.Container, "outcome", s.Outcome, "err", s.Error)
	}
	if hook != nil {
		hook(ctx, h.ID(), h.Name(), stack, swaps)
	}
}
