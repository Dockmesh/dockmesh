package main

import (
	"bytes"
	"testing"
)

func TestPrintDeployWarnings(t *testing.T) {
	var b bytes.Buffer
	printDeployWarnings(&b, map[string]any{
		"warnings": []any{"../shared leaves the stack directory"},
		"compose_warnings": []any{
			map[string]any{"key": "networks.back.ipam", "message": "Docker chooses the subnet."},
			map[string]any{"service": "web", "key": "init", "message": "No init."},
		},
	})
	want := "  Warning: ../shared leaves the stack directory\n" +
		"  Not applied: networks.back.ipam: Docker chooses the subnet.\n" +
		"  Not applied: web.init: No init.\n"
	if b.String() != want {
		t.Errorf("got %q, want %q", b.String(), want)
	}
}
