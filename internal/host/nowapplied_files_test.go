package host

import (
	"testing"

	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/moby/moby/api/types/container"
)

// A stack that reads an env_file of its folder lists its settings too: the
// load gets the checked files. Without them the load failed and nothing
// was listed, so the deploy went ahead unasked.
func TestNowAppliedWithReferencedFiles(t *testing.T) {
	const yaml = "services:\n  app:\n    image: busybox\n    mem_limit: 64m\n    env_file: app.env\n"
	classic := container.Summary{Labels: map[string]string{compose.LabelProject: "demo", compose.LabelManaged: "true"}}
	h := &engineHost{fakeHost: fakeHost{id: "a1", name: "edge-1", rows: []container.Summary{classic}}, engine: compose.EngineCompose}
	ctx := compose.WithStackFiles(t.Context(), map[string][]byte{"app.env": []byte("A=1\n")})
	got, err := NowApplied(ctx, h, "demo", yaml, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Key != "mem_limit" {
		t.Fatalf("NowApplied = %v", got)
	}
}
