package compose

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	composeapi "github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/api/types/container"
)

func classicReplica(stack, service string) container.Summary {
	return container.Summary{Labels: map[string]string{LabelProject: stack, LabelService: service, LabelManaged: "true"}}
}

func TestCheckSwitch(t *testing.T) {
	tests := []struct {
		name         string
		yaml         string
		running      []container.Summary
		wantApplied  []string
		wantRefused  []string
		wantReplicas []ReplicaCount
	}{
		{
			name:        "nothing changes",
			yaml:        "services:\n  app:\n    image: busybox\n",
			running:     []container.Summary{classicReplica("sw", "app")},
			wantApplied: []string{}, wantRefused: []string{}, wantReplicas: []ReplicaCount{},
		},
		{
			name:        "settings that start to apply",
			yaml:        "services:\n  app:\n    image: busybox\n    mem_limit: 64m\n    devices: [\"/dev/null:/dev/x\"]\n",
			wantApplied: []string{"app devices", "app mem_limit"}, wantRefused: []string{}, wantReplicas: []ReplicaCount{},
		},
		{
			name: "every refused key, one per service, hooks included",
			yaml: "services:\n  a:\n    build: .\n  b:\n    image: busybox\n    use_api_socket: true\n" +
				"  c:\n    image: busybox\n    security_opt: [\"seccomp=/etc/x.json\"]\n" +
				"  d:\n    image: busybox\n    pre_start:\n      - command: [\"true\"]\n        image: busybox\n        labels: {\"" + composeapi.HookLabel + "\": \"x\"}\n" +
				"  e:\n    image: busybox\n    security_opt: [\"seccomp=unconfined\"]\n",
			wantApplied:  []string{"e security_opt"},
			wantRefused:  []string{"a build", "b use_api_socket", "c security_opt: seccomp=<file>", "d labels: " + composeapi.HookLabel},
			wantReplicas: []ReplicaCount{},
		},
		{
			name: "replicas the adoption keeps",
			yaml: "services:\n  web:\n    image: busybox\n    deploy:\n      replicas: 3\n" +
				"  same:\n    image: busybox\n    scale: 2\n  new:\n    image: busybox\n    scale: 2\n  free:\n    image: busybox\n",
			running: []container.Summary{
				classicReplica("sw", "web"), classicReplica("sw", "same"), classicReplica("sw", "same"),
				classicReplica("sw", "free"), classicReplica("sw", "free"),
				classicReplica("other", "web"), classicReplica("other", "web"),
				{Labels: map[string]string{LabelProject: "sw", LabelService: "web", composeapi.HookIndexLabel: "0"}},
			},
			wantApplied: nil, wantRefused: []string{},
			wantReplicas: []ReplicaCount{{Service: "web", File: 3, Running: 1}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(tt.yaml), 0o600); err != nil {
				t.Fatal(err)
			}
			proj, err := LoadProject(WithEngine(context.Background(), EngineCompose), dir, "sw", "")
			if err != nil {
				t.Fatal(err)
			}
			got := CheckSwitch(proj, tt.running)
			keys := func(ws []KeyWarning) []string {
				out := []string{}
				for _, w := range ws {
					out = append(out, w.Service+" "+w.Key)
				}
				slices.Sort(out)
				return out
			}
			if tt.wantApplied != nil && !slices.Equal(keys(got.NowApplied), tt.wantApplied) {
				t.Errorf("now applied = %q, want %q", keys(got.NowApplied), tt.wantApplied)
			}
			if !slices.Equal(keys(got.Refused), tt.wantRefused) {
				t.Errorf("refused = %q, want %q", keys(got.Refused), tt.wantRefused)
			}
			for _, w := range got.Refused {
				if w.Message == "" {
					t.Errorf("refused %s %s has no message", w.Service, w.Key)
				}
			}
			if !slices.Equal(got.Replicas, tt.wantReplicas) {
				t.Errorf("replicas = %+v, want %+v", got.Replicas, tt.wantReplicas)
			}
			if got.NowApplied == nil || got.Refused == nil || got.Replicas == nil {
				t.Error("a list is nil: the API answers null instead of []")
			}
		})
	}
}
