package compose

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
)

func init() { undoSettle = 40 * time.Millisecond }

// Docker stops the old container again right after the undo started it, as
// a restart of the daemon does: the swap stays open, and the next look
// starts the container again before the mark goes.
func TestUndoneSwapWaitsForTheOldContainer(t *testing.T) {
	e := newEngine(testImages)
	e.put("old", "demo-web-1", "demo", container.StateExited, swapVolume)
	e.put("p", swapParked, "demo", container.StateCreated, swapVolume, swapParked, "old+")
	e.exitOnStart = 1
	s := e.service(t)

	got, err := s.ResolveInterrupted(t.Context(), "demo")
	if err != nil || len(got) != 1 || got[0].Outcome != "" || !strings.Contains(got[0].Error, "stopped right after") {
		t.Fatalf("first look: %+v, %v", got, err)
	}
	if names := e.names(); !slices.Contains(names, swapParked) {
		t.Fatalf("the mark of the open swap is gone: %v", names)
	}
	got, err = s.ResolveInterrupted(t.Context(), "demo")
	if err != nil || len(got) != 1 || got[0].Outcome != SwapUndone || got[0].Error != "" {
		t.Fatalf("second look: %+v, %v", got, err)
	}
	if c := e.get(t, "demo-web-1"); c.state != container.StateRunning {
		t.Errorf("the old container is %s", c.state)
	}
}

// A container that never stays up is reported and doesn't keep the swap
// open for ever.
func TestUndoneSwapGivesUpOnACrashingContainer(t *testing.T) {
	e := newEngine(testImages)
	e.put("old", "demo-web-1", "demo", container.StateExited, swapVolume)
	e.put("p", swapParked, "demo", container.StateCreated, swapVolume, swapParked, "old+")
	e.exitOnStart = 9
	s := e.service(t)
	if got, err := s.ResolveInterrupted(t.Context(), "demo"); err != nil || len(got) != 1 || got[0].Outcome != "" {
		t.Fatalf("first look: %+v, %v", got, err)
	}
	got, err := s.ResolveInterrupted(t.Context(), "demo")
	if err != nil || len(got) != 1 || got[0].Outcome != SwapUndone || !strings.Contains(got[0].Error, "stopped right after") {
		t.Fatalf("second look: %+v, %v", got, err)
	}
	if names := e.names(); !slices.Equal(names, []string{"demo-web-1"}) {
		t.Errorf("containers = %v", names)
	}
}

// Docker goes away once the old container was told to start.
func TestUndoneSwapStaysOpenWhenDockerGoesAway(t *testing.T) {
	e := newEngine(testImages)
	e.put("old", "demo-web-1", "demo", container.StateExited, swapVolume)
	e.put("p", swapParked, "demo", container.StateCreated, swapVolume, swapParked, "old+")
	e.dieAfter = "restart demo-web-1"
	s := e.service(t)
	if got, err := s.ResolveInterrupted(t.Context(), "demo"); err != nil || len(got) != 1 || got[0].Outcome != "" || got[0].Error == "" {
		t.Fatalf("while Docker is away: %+v, %v", got, err)
	}
	e.revive()
	e.exited(t, "demo-web-1", 0)
	if got, err := s.ResolveInterrupted(t.Context(), "demo"); err != nil || len(got) != 1 || got[0].Outcome != SwapUndone || got[0].Error != "" {
		t.Fatalf("after the restart: %+v, %v", got, err)
	}
	if c := e.get(t, "demo-web-1"); c.state != container.StateRunning {
		t.Errorf("the old container is %s", c.state)
	}
}
