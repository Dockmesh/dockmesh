package host

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"

	"github.com/dockmesh/dockmesh/internal/agents"
)

// recordedOps notes what OpRecorder hears.
type recordedOps struct {
	mu     sync.Mutex
	begun  []string
	ended  []error
	clears int
}

func (r *recordedOps) Begin(_ context.Context, hostID, stack, op string) func(error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.begun = append(r.begun, hostID+" "+stack+" "+op)
	return func(err error) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.ended = append(r.ended, err)
	}
}

func (r *recordedOps) Clear(context.Context, string, string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.clears++
	return nil
}

// An agent deploy or scale is recorded until it ends; one that fails, or
// whose agent is lost, ends with the error, and a stop clears the stack.
func TestRemoteRecordsUnfinishedOps(t *testing.T) {
	for _, tt := range []struct {
		name    string
		fail    bool
		call    func(h *RemoteHost) error
		begun   string
		wantErr bool
		clears  int
	}{
		{"deploy fails", true, func(h *RemoteHost) error {
			_, err := h.DeployStack(t.Context(), "demo", "services:\n  web:\n    image: app\n", "")
			return err
		}, "a1 demo deploy", true, 0},
		{"deploy succeeds", false, func(h *RemoteHost) error {
			_, err := h.DeployStack(t.Context(), "demo", "services:\n  web:\n    image: app\n", "")
			return err
		}, "a1 demo deploy", false, 0},
		{"scale fails", true, func(h *RemoteHost) error {
			_, err := h.ScaleService(t.Context(), "demo", "services:\n  web:\n    image: app\n", "", "web", 3)
			return err
		}, "a1 demo scale", true, 0},
		{"stop", false, func(h *RemoteHost) error { return h.StopStack(t.Context(), "demo") }, "", false, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ag, stop := agents.NewLoopback("a1", agents.HelloPayload{ProtocolVersion: agents.ProtocolVersion,
				Capabilities: []string{agents.CapReservedLabels}},
				func(f agents.Frame, reply func(agents.Frame)) {
					env := agents.ResponseEnvelope{OK: true, Data: json.RawMessage(`{}`)}
					switch f.Type {
					case agents.FrameReqContainerList:
						env.Data = json.RawMessage(`[]`)
					case agents.FrameReqStackDeploy, agents.FrameReqStackScale:
						if tt.fail {
							env = agents.ResponseEnvelope{OK: false, Error: "service web did not become ready"}
						}
					}
					payload, _ := json.Marshal(env)
					reply(agents.Frame{Type: agents.FrameRes, ID: f.ID, Payload: payload})
				})
			t.Cleanup(stop)
			ops := &recordedOps{}
			h := NewRemote("a1", "edge-1", &fakeLive{ag: ag})
			h.ops = ops
			err := tt.call(h)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, want error %v", err, tt.wantErr)
			}
			if tt.begun == "" {
				if len(ops.begun) != 0 || ops.clears != tt.clears {
					t.Fatalf("begun %v, clears %d, want none and %d", ops.begun, ops.clears, tt.clears)
				}
				return
			}
			if len(ops.begun) != 1 || ops.begun[0] != tt.begun || len(ops.ended) != 1 {
				t.Fatalf("begun %v, ended %v, want %q once", ops.begun, ops.ended, tt.begun)
			}
			if (ops.ended[0] != nil) != tt.wantErr || (tt.wantErr && !errors.Is(ops.ended[0], err) && ops.ended[0].Error() != err.Error()) {
				t.Errorf("ended with %v, want the operation's error %v", ops.ended[0], err)
			}
		})
	}
}
