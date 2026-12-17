package host

import (
	"errors"
	"testing"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/compose"
)

// Agents load a copy without the stack folder's other files, so a deploy
// that needs them is refused before the agent is asked.
func TestRemoteRefusesStackFiles(t *testing.T) {
	asked := 0
	ag, stop := agents.NewLoopback("a1", agents.HelloPayload{ProtocolVersion: agents.ProtocolVersion, Capabilities: []string{agents.CapReservedLabels}},
		func(f agents.Frame, reply func(agents.Frame)) { asked++ })
	t.Cleanup(stop)
	h := NewRemote("a1", "edge-1", &fakeLive{ag: ag})
	ctx := compose.WithStackFiles(t.Context(), map[string][]byte{"db.env": []byte("PW=x\n")})
	const yaml = "services:\n  web:\n    image: app\n    env_file: db.env\n"
	_, err := h.DeployStack(ctx, "demo", yaml, "")
	if !errors.Is(err, compose.ErrComposeFileRef) {
		t.Errorf("deploy: %v", err)
	}
	if _, err := h.ScaleService(ctx, "demo", yaml, "", "web", 2); !errors.Is(err, compose.ErrComposeFileRef) {
		t.Errorf("scale: %v", err)
	}
	if _, err := h.CheckScale(ctx, "demo", yaml, "", "web"); !errors.Is(err, compose.ErrComposeFileRef) {
		t.Errorf("check scale: %v", err)
	}
	if asked != 0 {
		t.Errorf("the agent was asked %d times", asked)
	}
}
