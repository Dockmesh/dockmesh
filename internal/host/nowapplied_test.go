package host

import (
	"context"
	"errors"
	"testing"

	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/moby/moby/api/types/container"
)

type engineHost struct {
	fakeHost
	engine compose.Engine
}

func (h *engineHost) EngineContext(ctx context.Context) context.Context {
	return compose.WithEngine(ctx, h.engine)
}

func TestNowApplied(t *testing.T) {
	const yaml = "services:\n  app:\n    image: busybox\n    mem_limit: 64m\n"
	classic := container.Summary{Labels: map[string]string{compose.LabelProject: "demo", compose.LabelManaged: "true"}}
	library := container.Summary{Labels: map[string]string{compose.LabelProject: "demo", compose.LabelManaged: "true", "com.docker.compose.config-hash": "h"}}
	tests := []struct {
		name   string
		engine compose.Engine
		rows   []container.Summary
		err    error
		want   int
		fails  bool
	}{
		{"classic containers on compose", compose.EngineCompose, []container.Summary{classic}, nil, 1, false},
		{"adopted already", compose.EngineCompose, []container.Summary{library}, nil, 0, false},
		{"new stack", compose.EngineCompose, nil, nil, 0, false},
		{"host on classic", compose.EngineClassic, []container.Summary{classic}, nil, 0, false},
		{"host doesn't answer", compose.EngineCompose, nil, errors.New("offline"), 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := &engineHost{fakeHost: fakeHost{id: "a1", name: "edge-1", rows: tt.rows, err: tt.err}, engine: tt.engine}
			got, err := NowApplied(t.Context(), h, "demo", yaml, "")
			if (err != nil) != tt.fails {
				t.Fatalf("err = %v", err)
			}
			if len(got) != tt.want {
				t.Errorf("NowApplied = %v, want %d", got, tt.want)
			}
		})
	}
}
