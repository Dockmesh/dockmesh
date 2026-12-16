package host

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/moby/moby/api/types/container"
)

// A deploy and a scale on an agent first resolve what an earlier crash
// left, and the hook hears about it. An older agent isn't asked.
func TestRemoteResolvesInterruptedFirst(t *testing.T) {
	for _, tt := range []struct {
		name string
		caps []string
		want []string
	}{
		{"agent with the capability", []string{agents.CapReservedLabels, agents.CapInterruptedSwaps}, []string{
			agents.FrameReqStackResolveInterrupted, agents.FrameReqStackDeploy, agents.FrameReqStackResolveInterrupted, agents.FrameReqStackScale}},
		{"older agent", []string{agents.CapReservedLabels}, []string{agents.FrameReqStackDeploy, agents.FrameReqStackScale}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var asked []string
			ag, stop := agents.NewLoopback("a1", agents.HelloPayload{ProtocolVersion: agents.ProtocolVersion, Capabilities: tt.caps},
				func(f agents.Frame, reply func(agents.Frame)) {
					asked = append(asked, f.Type)
					data := json.RawMessage(`{}`)
					if f.Type == agents.FrameReqStackResolveInterrupted {
						data = json.RawMessage(`[{"service":"web","container":"demo-web-1","outcome":"finished"}]`)
					}
					payload, _ := json.Marshal(agents.ResponseEnvelope{OK: true, Data: data})
					reply(agents.Frame{Type: agents.FrameRes, ID: f.ID, Payload: payload})
				})
			t.Cleanup(stop)
			h := NewRemote("a1", "edge-1", &fakeLive{ag: ag})
			heard := 0
			h.onInterrupted = func(_ context.Context, hostID, hostName, stack string, swaps []compose.InterruptedSwap) {
				heard++
				if hostID != "a1" || hostName != "edge-1" || stack != "demo" || len(swaps) != 1 || swaps[0].Outcome != compose.SwapFinished {
					t.Errorf("hook got %s %s %s %+v", hostID, hostName, stack, swaps)
				}
			}
			const yaml = "services:\n  web:\n    image: app\n"
			if _, err := h.DeployStack(t.Context(), "demo", yaml, ""); err != nil {
				t.Fatal(err)
			}
			if _, err := h.ScaleService(t.Context(), "demo", yaml, "", "web", 1); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(asked, tt.want) {
				t.Errorf("frames = %v, want %v", asked, tt.want)
			}
			if want := len(tt.want) - 2; heard != want {
				t.Errorf("hook ran %d times, want %d", heard, want)
			}
		})
	}
}

type swapHost struct {
	fakeHost
	containers []container.Summary
	resolved   []string
}

func (h *swapHost) ID() string   { return "a1" }
func (h *swapHost) Name() string { return "edge-1" }
func (h *swapHost) ListContainers(context.Context, bool) ([]container.Summary, error) {
	return h.containers, nil
}
func (h *swapHost) resolveInterrupted(_ context.Context, stack string) {
	h.resolved = append(h.resolved, stack)
}

func TestRegistryResolvesOnlyInterruptedAndFreeStacks(t *testing.T) {
	c := func(stack, name, mark string) container.Summary {
		return container.Summary{Names: []string{"/" + name}, State: container.StateCreated,
			Labels: map[string]string{compose.LabelProject: stack, compose.LabelSwap: mark}}
	}
	h := &swapHost{containers: []container.Summary{
		c("demo", "demo-web-1-dmold-1", "demo-web-1-dmold-1 gone"),
		c("demo", "demo-api-1-dmold-1", "demo-api-1-dmold-1 gone"),
		c("busy", "busy-web-1-dmold-1", "busy-web-1-dmold-1 gone"),
		c("fine", "fine-web-1", ""),
	}}
	var locked, released []string
	err := NewFixedRegistry(h).ResolveInterrupted(t.Context(), "a1", []string{"asked"}, func(stack string) (func(), error) {
		if stack == "busy" {
			return nil, errors.New("deploy is running")
		}
		locked = append(locked, stack)
		return func() { released = append(released, stack) }, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"asked", "demo"}
	if !slices.Equal(h.resolved, want) || !slices.Equal(locked, want) || !slices.Equal(released, want) {
		t.Errorf("resolved %v, locked %v, released %v, want %v", h.resolved, locked, released, want)
	}
}

func TestCleanSwapsBoundsAgentAnswer(t *testing.T) {
	in := make([]compose.InterruptedSwap, maxAgentSwaps+50)
	in[0] = compose.InterruptedSwap{Service: "web", Container: "web\n\nClick here", Outcome: "owned", Error: strings.Repeat("x\r\n", 1000)}
	in[1] = compose.InterruptedSwap{Container: "demo-web-1", Outcome: compose.SwapUndone}
	out := cleanSwaps(in)
	if len(out) != maxAgentSwaps {
		t.Errorf("%d swaps", len(out))
	}
	if s := out[0]; s.Outcome != "" || strings.ContainsAny(s.Container+s.Error, "\r\n") || len(s.Error) > maxAgentSwapText+len("…") {
		t.Errorf("not cleaned: %+v", s)
	}
	if out[1].Outcome != compose.SwapUndone || out[1].Error != "" {
		t.Errorf("changed: %+v", out[1])
	}
	if out[2].Error == "" {
		t.Error("a missing outcome without an error passes as resolved")
	}
}
