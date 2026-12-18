package main

import (
	"bytes"
	"encoding/json"
	"reflect"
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

func TestHostlessRows(t *testing.T) {
	var all []stackListEntry
	err := json.Unmarshal([]byte(`[
		{"name": "blog", "deployment": {"host_id": "local", "status": "deployed"}},
		{"name": "shop", "hostless": {"reason": "no_host", "hosts": []}},
		{"name": "wiki", "hostless": {"reason": "several_hosts", "hosts": [{"id": "a1", "name": "edge-1"}, {"id": "local", "name": "Local"}]}}
	]`), &all)
	if err != nil {
		t.Fatal(err)
	}
	head, rows := hostlessRows(hostlessOnly(all))
	want := [][]string{
		{"shop", "no host runs its containers", "-"},
		{"wiki", "containers run on several hosts", "edge-1 (a1), Local (local)"},
	}
	if len(head) != 3 || !reflect.DeepEqual(rows, want) {
		t.Errorf("%v %v", head, rows)
	}
}
