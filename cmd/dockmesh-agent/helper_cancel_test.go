package main

import (
	"context"
	"testing"

	"github.com/moby/moby/client"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/docker/dockertest"
)

func TestCancelledCreateLeavesNoHelper(t *testing.T) {
	open := agents.StreamOpen{StreamID: "s1", Params: map[string]any{"volume": "data"}}
	for name, run := range map[string]func(*client.Client, *streamReg) error{
		"export": func(cli *client.Client, reg *streamReg) error { return runVolumeExportStream(nil, cli, open, reg) },
		"import": func(cli *client.Client, reg *streamReg) error { return runVolumeImportStream(nil, cli, open, reg) },
	} {
		t.Run(name, func(t *testing.T) {
			dockertest.CancelledCreate(t, func(ctx context.Context, cli *client.Client) error {
				return run(cli, &streamReg{ctx: ctx})
			})
		})
	}
}
