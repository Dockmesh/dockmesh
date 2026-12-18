package host

import (
	"errors"
	"maps"
	"strings"
	"testing"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/compose"
)

// An agent without CapReferencedFiles loads a copy without the stack
// folder's other files, so a deploy that needs them is refused before the
// agent is asked.
func TestRemoteRefusesStackFiles(t *testing.T) {
	asked := 0
	ag, stop := agents.NewLoopback("a1", agents.HelloPayload{ProtocolVersion: agents.ProtocolVersion, Capabilities: []string{agents.CapReservedLabels}},
		func(f agents.Frame, reply func(agents.Frame)) { asked++ })
	t.Cleanup(stop)
	h := NewRemote("a1", "edge-1", &fakeLive{ag: ag})
	ctx := compose.WithStackFiles(t.Context(), map[string][]byte{"db.env": []byte("PW=x\n")})
	const yaml = "services:\n  web:\n    image: app\n    env_file: db.env\n"
	_, err := h.DeployStack(ctx, "demo", yaml, "")
	if !errors.Is(err, compose.ErrComposeFileRef) || !strings.Contains(err.Error(), "update the agent") {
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

// A current agent gets exactly the bytes the server checked; files too
// large for one request are refused before it is asked.
func TestRemoteSendsReferencedFiles(t *testing.T) {
	const yaml = "services:\n  web:\n    image: app\n    env_file: db.env\n"
	caps := []string{agents.CapReservedLabels, agents.CapReferencedFiles}

	reqs := make(chan agents.StackDeployReq, 1)
	h := deployAgent(t, caps, reqs)
	files := map[string][]byte{"db.env": []byte("PW=x\n"), "conf/labels": []byte("a=b\n")}
	if _, err := h.DeployStack(compose.WithStackFiles(t.Context(), files), "demo", yaml, ""); err != nil {
		t.Fatal(err)
	}
	if got := <-reqs; !maps.EqualFunc(got.Referenced, files, func(a, b []byte) bool { return string(a) == string(b) }) {
		t.Errorf("referenced = %q", got.Referenced)
	}

	big := map[string][]byte{"a.env": make([]byte, maxReferencedBytes/2+1), "b.env": make([]byte, maxReferencedBytes/2)}
	if _, err := h.DeployStack(compose.WithStackFiles(t.Context(), big), "demo", yaml, ""); !errors.Is(err, compose.ErrComposeFileRef) {
		t.Errorf("too large: %v", err)
	}
	select {
	case r := <-reqs:
		t.Errorf("asked with %d files", len(r.Referenced))
	default:
	}
}

// A deploy whose request would not fit one frame is refused before the
// agent is asked; the agent would drop the whole connection on it.
func TestRemoteDeployFitsFrame(t *testing.T) {
	reqs := make(chan agents.StackDeployReq, 1)
	h := deployAgent(t, []string{agents.CapReservedLabels, agents.CapReferencedFiles}, reqs)
	big := "services:\n  web:\n    image: app\n    labels:\n      pad: \"" + strings.Repeat("x", agents.MaxFrameBytes) + "\"\n"
	if _, err := h.DeployStack(t.Context(), "demo", big, ""); !errors.Is(err, compose.ErrComposeFileRef) {
		t.Fatalf("err = %v", err)
	}
	select {
	case <-reqs:
		t.Error("the agent was asked")
	default:
	}
}
