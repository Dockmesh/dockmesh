package handlers

import (
	"testing"

	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/envfile"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

func TestSwarmEnvFileGetsNoGlobals(t *testing.T) {
	snap := &stacks.Snapshot{Name: "s", Detail: &stacks.Detail{Name: "s", Compose: "services: {}\n", Env: "A=1\n"}}
	env := envfile.WithGlobals([]string{"G_SECRET=s3cret"}, "A=1\n")
	out, refusals := swarmEnvFiles(snap, []compose.EnvFileRef{{Service: "app", Path: ".env", Required: true}}, env, "")
	if len(refusals) != 0 {
		t.Fatalf("refusals = %v", refusals)
	}
	if got := string(out[".env"]); got != "A=1\n" {
		t.Errorf(".env for env_file = %q, want the stack's own lines", got)
	}
}
