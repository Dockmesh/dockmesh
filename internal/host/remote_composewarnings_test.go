package host

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/envfile"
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
		{"current agent", []string{agents.CapComposeDependsOn, agents.CapReferencedFiles}, nil},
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

// Before CapReferencedFiles an agent gave env_file: .env the global
// variables too and read .env the legacy way.
func TestOutdatedAgentGetsEnvWarnings(t *testing.T) {
	const yaml = "services:\n  api:\n    image: a:${TAG}\n    env_file: [./.env]\n  db:\n    image: b\n"
	const plain = "TAG=1\n"
	tests := []struct {
		name    string
		caps    []string
		env     string
		reading envfile.Reading
		want    []string
	}{
		{"globals", []string{agents.CapComposeDependsOn}, envfile.WithGlobals([]string{"TOKEN=t"}, plain), envfile.Legacy, []string{"api:env_file"}},
		{"no globals", []string{agents.CapComposeDependsOn}, plain, envfile.Compose, nil},
		{"quotes", []string{agents.CapComposeDependsOn}, "TAG=\"1\"\n", envfile.Compose, []string{":.env"}},
		{"quotes, legacy reading", []string{agents.CapComposeDependsOn}, "TAG=\"1\"\n", envfile.Legacy, nil},
		{"multi-line value", []string{agents.CapComposeDependsOn}, "TAG=1\nKEY=\"begin\nMIIBkey==\nend\"\n", envfile.Compose, []string{":.env"}},
		{"current agent", []string{agents.CapComposeDependsOn, agents.CapReferencedFiles}, envfile.WithGlobals([]string{"TOKEN=t"}, "TAG=\"1\"\n"), envfile.Compose, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := deployAgent(t, tt.caps, make(chan agents.StackDeployReq, 1))
			res, err := h.DeployStack(compose.WithEnvReading(t.Context(), tt.reading), "demo", yaml, tt.env)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, w := range res.ComposeWarnings {
				got = append(got, w.Service+":"+w.Key)
				if strings.Contains(w.Message, "TOKEN") || strings.Contains(w.Message, "MIIB") {
					t.Errorf("shows a global variable or a value: %s", w.Message)
				}
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("warnings = %v, want %v", got, tt.want)
			}
		})
	}
}

// The server names the missing file itself; an agent only knows that its
// copy lacks one.
func TestRemoteDeployNamesTheMissingFile(t *testing.T) {
	const yaml = "services:\n  api:\n    image: a\n    env_file: extra.env\n"
	_, _, missing := compose.ReferencedFiles(t.Context(), t.TempDir(), "demo", "", "", []byte(yaml), nil)
	reqs := make(chan agents.StackDeployReq, 1)
	h := deployAgent(t, []string{agents.CapReferencedFiles, agents.CapReservedLabels}, reqs)
	_, err := h.DeployStack(compose.WithMissingFile(t.Context(), missing), "demo", yaml, "")
	if err == nil || !strings.Contains(err.Error(), "extra.env not found in the stack folder") || len(reqs) != 0 {
		t.Errorf("err = %v, %d requests", err, len(reqs))
	}
}
