package main

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestEngineCheckRows(t *testing.T) {
	var c engineCheck
	err := json.Unmarshal([]byte(`{"host_id": "local", "engine": {"setting": "classic", "active": "classic"}, "stacks": [
		{"name": "shop", "state": "classic", "env_reading": "legacy", "env_keys": ["PASSWORD"],
		 "now_applied": [{"service": "web", "key": "mem_limit"}], "refused": [{"service": "db", "key": "use_api_socket"}],
		 "replicas": [{"service": "web", "file": 3, "running": 1}]},
		{"name": "blog", "state": "adopted", "env_reading": "compose", "env_keys": [], "now_applied": [], "refused": [], "replicas": []},
		{"name": "wiki", "state": "not_running", "env_reading": "legacy", "env_hidden": true, "env_keys": [],
		 "now_applied": [], "refused": [], "replicas": [], "error": "the stack could not be checked"},
		{"name": "old", "state": "classic", "env_reading": "legacy", "env_unreadable": true, "env_keys": [], "now_applied": [], "refused": [], "replicas": []},
		{"name": "same", "state": "classic", "env_reading": "legacy", "env_keys": [], "now_applied": [], "refused": [], "replicas": []}
	]}`), &c)
	if err != nil {
		t.Fatal(err)
	}
	head, rows := engineCheckRows(c)
	want := [][]string{
		{"shop", "classic", "web: mem_limit", "db: use_api_socket", "web: keeps 1 (file 3)", "legacy: PASSWORD", "-"},
		{"blog", "adopted", "-", "-", "-", "-", "-"},
		{"wiki", "not_running", "-", "-", "-", "legacy (keys hidden)", "the stack could not be checked"},
		{"old", "classic", "-", "-", "-", "legacy (unreadable with compose's rules)", "-"},
		{"same", "classic", "-", "-", "-", "legacy", "-"},
	}
	if len(head) != 7 {
		t.Errorf("header %v", head)
	}
	for i := range want {
		if i >= len(rows) || !reflect.DeepEqual(rows[i], want[i]) {
			t.Errorf("row %d = %q, want %q", i, rows[min(i, len(rows)-1)], want[i])
		}
	}
}
