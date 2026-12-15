package host

import (
	"context"
	"slices"
	"testing"

	"github.com/dockmesh/dockmesh/internal/agents"
)

func TestOutdatedAgentGetsComposeWarnings(t *testing.T) {
	const yaml = "services:\n  api:\n    image: a\n    env_file: .env\n    init: true\n    depends_on: [db]\n  db:\n    image: b\n"
	tests := []struct {
		name string
		caps []string
		want []string
	}{
		{"outdated agent", nil, []string{"api:depends_on", "api:init"}},
		// The fake agent reports none, and the server must not add any.
		{"current agent", []string{agents.CapComposeDependsOn}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := deployAgent(t, tt.caps, make(chan agents.StackDeployReq, 1))
			res, err := h.DeployStack(context.Background(), "demo", yaml, "A=1\n")
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, w := range res.ComposeWarnings {
				got = append(got, w.Service+":"+w.Key)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("warnings = %v, want %v", got, tt.want)
			}
		})
	}
}
