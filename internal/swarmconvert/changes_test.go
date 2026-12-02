package swarmconvert

import (
	"reflect"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/swarm"

	"github.com/dockmesh/dockmesh/internal/agents"
)

func TestChanges(t *testing.T) {
	three, five := uint64(3), uint64(5)
	base := func() swarm.ServiceSpec {
		return swarm.ServiceSpec{
			Annotations: swarm.Annotations{Name: "web_app", Labels: map[string]string{
				LabelNamespace: "web", LabelImage: "nginx:1", agents.LabelSpecHash: strings.Repeat("a", 64),
			}},
			TaskTemplate: swarm.TaskSpec{
				ContainerSpec: &swarm.ContainerSpec{Image: "nginx:1", Env: []string{"KEEP=1", "TOKEN=s3cret", "GONE=x"}},
				Networks:      []swarm.NetworkAttachmentConfig{{Target: "web_default"}},
			},
			Mode:         swarm.ServiceMode{Replicated: &swarm.ReplicatedService{Replicas: &three}},
			EndpointSpec: &swarm.EndpointSpec{Ports: []swarm.PortConfig{{TargetPort: 80, PublishedPort: 8080}}},
		}
	}
	nets := map[string]string{"id1": "web_default", "id2": "web_back"}
	tests := []struct {
		name   string
		mutate func(*swarm.ServiceSpec)
		want   []Change
	}{
		{"read back unchanged", func(s *swarm.ServiceSpec) {
			s.TaskTemplate.ContainerSpec.Image = "nginx:1@sha256:" + strings.Repeat("c", 64)
			s.TaskTemplate.Networks = []swarm.NetworkAttachmentConfig{{Target: "id1"}}
			s.Labels[agents.LabelSpecHash] = strings.Repeat("b", 64)
		}, nil},
		{"replicas are left to the caller", func(s *swarm.ServiceSpec) { s.Mode.Replicated.Replicas = &five }, nil},
		{"image", func(s *swarm.ServiceSpec) {
			s.TaskTemplate.ContainerSpec.Image = "nginx:2@sha256:" + strings.Repeat("c", 64)
		},
			[]Change{{Field: "image", From: "nginx:1", To: "nginx:2"}}},
		{"env by key only", func(s *swarm.ServiceSpec) {
			s.TaskTemplate.ContainerSpec.Env = []string{"KEEP=1", "TOKEN=n3w", "NEW=y"}
		}, []Change{{Field: "env", Added: []string{"NEW"}, Removed: []string{"GONE"}, Changed: []string{"TOKEN"}}}},
		{"ports", func(s *swarm.ServiceSpec) { s.EndpointSpec.Ports[0].PublishedPort = 9090 },
			[]Change{{Field: "ports", From: "8080:80/tcp", To: "9090:80/tcp"}}},
		{"network added", func(s *swarm.ServiceSpec) {
			s.TaskTemplate.Networks = []swarm.NetworkAttachmentConfig{{Target: "id1"}, {Target: "id2"}}
		}, []Change{{Field: "networks", From: "web_default", To: "web_back, web_default"}}},
		{"label value by key only", func(s *swarm.ServiceSpec) { s.Labels["team"] = "ops" },
			[]Change{{Field: "labels", Added: []string{"team"}}}},
		{"command without its value", func(s *swarm.ServiceSpec) { s.TaskTemplate.ContainerSpec.Args = []string{"--token=s3cret"} },
			[]Change{{Field: "command"}}},
		{"mode", func(s *swarm.ServiceSpec) { s.Mode = swarm.ServiceMode{Global: &swarm.GlobalService{}} },
			[]Change{{Field: "mode", From: "Replicated", To: "Global"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			running := base()
			tt.mutate(&running)
			got := Changes(base(), running, nets)
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("got %+v, want %+v", got, tt.want)
			}
			for _, c := range got {
				if strings.Contains(c.From+c.To, "s3cret") || strings.Contains(c.From+c.To, "n3w") {
					t.Fatalf("a value leaked: %+v", c)
				}
			}
		})
	}
}
