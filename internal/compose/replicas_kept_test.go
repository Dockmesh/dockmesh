package compose

import (
	"context"
	"testing"

	composeapi "github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/api/types/container"
)

func TestKeepsReplicas(t *testing.T) {
	t.Cleanup(func() { SetReplicaRecords(nil, nil) })
	var noted []string
	tests := []struct {
		name string
		ctx  context.Context
		kept func(string) bool
		want bool
	}{
		{"no record", context.Background(), nil, false},
		{"recorded", context.Background(), func(s string) bool { return s == "app" }, true},
		{"another stack recorded", context.Background(), func(s string) bool { return s == "other" }, false},
		{"request says keep", WithKeptReplicas(context.Background(), true), nil, true},
		{"request says follow, record says keep", WithKeptReplicas(context.Background(), false), func(string) bool { return true }, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			SetReplicaRecords(tt.kept, func(s string) error { noted = append(noted, s); return nil })
			if got := KeepsReplicas(tt.ctx, "app"); got != tt.want {
				t.Errorf("KeepsReplicas = %v, want %v", got, tt.want)
			}
		})
	}
	if err := NoteAdopted("app"); err != nil {
		t.Fatal(err)
	}
	if len(noted) != 1 || noted[0] != "app" {
		t.Errorf("noted = %v", noted)
	}
}

func TestHasClassicContainers(t *testing.T) {
	classic := container.Summary{Labels: map[string]string{LabelProject: "app", LabelManaged: "true"}}
	library := container.Summary{Labels: map[string]string{LabelProject: "app", LabelManaged: "true", composeapi.ConfigHashLabel: "h"}}
	hook := container.Summary{Labels: map[string]string{LabelProject: "app", LabelManaged: "true", composeapi.HookIndexLabel: "0"}}
	other := container.Summary{Labels: map[string]string{LabelProject: "other", LabelManaged: "true"}}
	tests := []struct {
		name string
		cs   []container.Summary
		want bool
	}{
		{"classic container", []container.Summary{library, classic}, true},
		{"only the library's", []container.Summary{library}, false},
		{"a hook", []container.Summary{hook}, false},
		{"another stack", []container.Summary{other}, false},
		{"none", nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := HasClassicContainers(tt.cs, "app"); got != tt.want {
				t.Errorf("HasClassicContainers = %v, want %v", got, tt.want)
			}
		})
	}
}
