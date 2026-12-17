package host

import (
	"encoding/json"
	"testing"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/compose"
)

// The server records a stack the agent will take over from classic before
// the deploy runs, so a deploy that fails halfway still keeps the counts.
func TestRemoteRecordsAdoptionBeforeDeploy(t *testing.T) {
	for _, tt := range []struct {
		name       string
		containers string
		want       []string
	}{
		{"classic containers", `[{"Labels":{"com.docker.compose.project":"demo","dockmesh.managed":"true"}}]`, []string{"demo"}},
		{"adopted already", `[{"Labels":{"com.docker.compose.project":"demo","dockmesh.managed":"true","com.docker.compose.config-hash":"h"}}]`, nil},
		{"another stack", `[{"Labels":{"com.docker.compose.project":"other","dockmesh.managed":"true"}}]`, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var noted []string
			compose.SetReplicaRecords(nil, func(s string) error { noted = append(noted, s); return nil })
			t.Cleanup(func() { compose.SetReplicaRecords(nil, nil) })
			s, _ := newEngines(t)
			if err := s.Set(t.Context(), "a1", compose.EngineCompose); err != nil {
				t.Fatal(err)
			}
			ag, stop := agents.NewLoopback("a1", agents.HelloPayload{ProtocolVersion: agents.ProtocolVersion,
				Capabilities: []string{agents.CapReservedLabels, agents.CapComposeEngine}},
				func(f agents.Frame, reply func(agents.Frame)) {
					env := agents.ResponseEnvelope{OK: true, Data: json.RawMessage(`{}`)}
					switch f.Type {
					case agents.FrameReqContainerList:
						env.Data = json.RawMessage(tt.containers)
					case agents.FrameReqStackDeploy:
						env = agents.ResponseEnvelope{OK: false, Error: "service web did not become ready"}
					}
					payload, _ := json.Marshal(env)
					reply(agents.Frame{Type: agents.FrameRes, ID: f.ID, Payload: payload})
				})
			t.Cleanup(stop)
			h := NewRemote("a1", "edge-1", &fakeLive{ag: ag})
			h.engines = s
			if _, err := h.DeployStack(t.Context(), "demo", "services:\n  web:\n    image: app\n", ""); err == nil {
				t.Fatal("the failing deploy succeeded")
			}
			if len(noted) != len(tt.want) || (len(noted) > 0 && noted[0] != tt.want[0]) {
				t.Errorf("recorded %v, want %v", noted, tt.want)
			}
		})
	}
}
