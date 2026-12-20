package agents

import (
	"reflect"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/swarm"
)

func TestSwarmPlacementFrom(t *testing.T) {
	two := uint64(2)
	svc := swarm.Service{
		ID: "s1",
		Spec: swarm.ServiceSpec{
			Annotations: swarm.Annotations{Name: "app_web", Labels: map[string]string{LabelStackNamespace: "app"}},
			Mode:        swarm.ServiceMode{Replicated: &swarm.ReplicatedService{Replicas: &two}},
			TaskTemplate: swarm.TaskSpec{
				ContainerSpec: &swarm.ContainerSpec{Image: "web:1", Env: []string{"PASSWORD=hunter2"}, Mounts: []mount.Mount{
					{Type: mount.TypeVolume, Source: "app_data", Target: "/data"},
					{Type: mount.TypeVolume, Source: "app_local", Target: "/local", VolumeOptions: &mount.VolumeOptions{DriverConfig: &mount.Driver{Name: "local"}}},
					{Type: mount.TypeVolume, Source: "app_nfs", Target: "/nfs", VolumeOptions: &mount.VolumeOptions{DriverConfig: &mount.Driver{Name: "local", Options: map[string]string{"type": "nfs", "o": "addr=10.0.0.1,password=secret"}}}},
					{Type: mount.TypeVolume, Source: "app_plugin", Target: "/p", VolumeOptions: &mount.VolumeOptions{DriverConfig: &mount.Driver{Name: "rexray/ebs"}}},
					{Type: mount.TypeBind, Source: "/srv/app", Target: "/srv"},
					{Type: mount.TypeTmpfs, Target: "/tmp"},
				}},
				Placement: &swarm.Placement{Constraints: []string{"node.labels.zone == a"}, MaxReplicas: 1,
					Platforms: []swarm.Platform{{OS: "linux", Architecture: "amd64"}}},
				Resources: &swarm.ResourceRequirements{Reservations: &swarm.Resources{NanoCPUs: 5e8, MemoryBytes: 1 << 28}},
			},
			EndpointSpec: &swarm.EndpointSpec{Ports: []swarm.PortConfig{
				{Protocol: "tcp", TargetPort: 80, PublishedPort: 8080, PublishMode: swarm.PortConfigPublishModeHost},
				{Protocol: "tcp", TargetPort: 443, PublishedPort: 8443, PublishMode: swarm.PortConfigPublishModeIngress},
			}},
		},
	}
	tasks := []swarm.Task{
		{ID: "t1", ServiceID: "s1", NodeID: "n1", DesiredState: swarm.TaskStateRunning, Status: swarm.TaskStatus{State: swarm.TaskStateRunning}},
		{ID: "t2", ServiceID: "s1", NodeID: "n1", DesiredState: swarm.TaskStateShutdown, Status: swarm.TaskStatus{State: swarm.TaskStateShutdown}},
	}
	got := SwarmPlacementFrom([]swarm.Node{{ID: "n1", Spec: swarm.NodeSpec{Role: swarm.NodeRoleWorker}}}, []swarm.Service{svc}, tasks)
	if len(got.Services) != 1 || len(got.Tasks) != 1 || got.Tasks[0].ID != "t1" || len(got.Nodes) != 1 {
		t.Fatalf("got %+v", got)
	}
	s := got.Services[0]
	want := SwarmPlacementService{
		ID: "s1", Name: "app_web", Stack: "app", Mode: "replicated", Replicas: &two,
		Constraints: []string{"node.labels.zone == a"}, Platforms: []SwarmPlatform{{OS: "linux", Arch: "amd64"}},
		MaxPerNode: 1, ReserveNanoCPUs: 5e8, ReserveMemory: 1 << 28,
		HostPorts: []SwarmPort{{Protocol: "tcp", TargetPort: 80, PublishedPort: 8080, PublishMode: "host"}},
		LocalMounts: []SwarmLocalMount{
			{Type: "volume", Source: "app_data", Target: "/data"},
			{Type: "volume", Source: "app_local", Target: "/local"},
			{Type: "bind", Source: "/srv/app", Target: "/srv"},
		},
	}
	if !reflect.DeepEqual(s, want) {
		t.Fatalf("got  %+v\nwant %+v", s, want)
	}
	b := strings.Join([]string{s.Name, s.Stack}, " ")
	for _, m := range s.LocalMounts {
		b += m.Source
	}
	if strings.Contains(b, "secret") || strings.Contains(b, "hunter2") {
		t.Fatalf("driver options or env leaked: %s", b)
	}
}

func TestSanitizeSwarmPlacement(t *testing.T) {
	r := SanitizeSwarmPlacement(SwarmPlacementResp{
		Services: []SwarmPlacementService{
			{ID: "s1", Name: "a", Mode: "replicated", ReserveMemory: -5, Platforms: []SwarmPlatform{{OS: "Linux", Arch: "x86_64; rm"}},
				LocalMounts: []SwarmLocalMount{{Type: "bind\x00", Source: "/a\nb", Target: "/x"}}},
			{ID: "s1", Name: "dup", Mode: "replicated"},
			{ID: "", Name: "noid", Mode: "replicated"},
		},
		Tasks: []SwarmPlacementTask{{ID: "t1", ServiceID: "s1", NodeID: "N!"}, {ID: "t1", ServiceID: "s1"}, {ID: "t2"}},
	})
	if len(r.Services) != 1 || len(r.Tasks) != 1 {
		t.Fatalf("got %+v", r)
	}
	s := r.Services[0]
	if s.ReserveMemory != 0 || s.Platforms[0].OS != "linux" || s.Platforms[0].Arch != "" || s.LocalMounts[0].Type != "" || s.LocalMounts[0].Source != "/ab" {
		t.Fatalf("service %+v", s)
	}
	if r.Tasks[0].NodeID != "" {
		t.Fatalf("task %+v", r.Tasks[0])
	}
}
