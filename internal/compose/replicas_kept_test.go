package compose

import (
	"context"
	"testing"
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
			SetReplicaRecords(tt.kept, func(s string) { noted = append(noted, s) })
			if got := KeepsReplicas(tt.ctx, "app"); got != tt.want {
				t.Errorf("KeepsReplicas = %v, want %v", got, tt.want)
			}
		})
	}
	NoteAdopted("app")
	if len(noted) != 1 || noted[0] != "app" {
		t.Errorf("noted = %v", noted)
	}
}
