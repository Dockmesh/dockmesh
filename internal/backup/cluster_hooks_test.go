package backup

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/dockmesh/dockmesh/internal/agents"
)

// A hook runs in every task on a node whose node-local copy is backed up,
// in the first task by slot when the service has no such copy, and never
// on a node without agent.
func TestClusterHooks(t *testing.T) {
	members := []clusterMember{{HostID: "h1", NodeID: "n1"}, {HostID: "h2", NodeID: "n2"}}
	svcs := []clusterService{
		{ID: "s1", Name: "app_web", Volumes: []string{"app_data"}},
		{ID: "s2", Name: "app_db", Volumes: []string{"app_files"}},
	}
	tk := func(svc, node string, slot int) agents.SwarmTask {
		return agents.SwarmTask{ServiceID: svc, NodeID: node, Slot: slot, ContainerID: "c-" + svc + "-" + node, State: "running", DesiredState: "running"}
	}
	plan := &ClusterPlan{ClusterID: "c1", Stack: "app", Volumes: []PlanVolume{
		{Name: "app_data", Class: ClassLocal, Services: []string{"app_web"}, Copies: []PlanCopy{{NodeID: "n1"}, {NodeID: "n2"}}},
		{Name: "app_files", Class: ClassShared, Services: []string{"app_db"}, Copies: []PlanCopy{{NodeID: "n1"}}},
	}}
	tests := []struct {
		name  string
		hook  string
		tasks []agents.SwarmTask
		want  []string
		err   string
	}{
		{name: "every planned node", hook: "web", tasks: []agents.SwarmTask{tk("s1", "n2", 2), tk("s1", "n1", 1)}, want: []string{"c-s1-n1", "c-s1-n2"}},
		{name: "full service name", hook: "app_web", tasks: []agents.SwarmTask{tk("s1", "n1", 1)}, want: []string{"c-s1-n1"}},
		{name: "shared volume: lowest slot", hook: "db", tasks: []agents.SwarmTask{tk("s2", "n2", 2), tk("s2", "n1", 3)}, want: []string{"c-s2-n2"}},
		{name: "planned node without a task", hook: "web", tasks: nil, err: "no running task"},
		{name: "node without agent", hook: "db", tasks: []agents.SwarmTask{tk("s2", "w1", 1)}, err: "node host-w1, which has no Dockmesh agent"},
		{name: "unknown service", hook: "cache", err: "service cache is not running"},
		{name: "dockmesh image", hook: "db", tasks: []agents.SwarmTask{{ServiceID: "s2", NodeID: "n1", ContainerID: "c", Image: "ghcr.io/dockmesh/dockmesh:0.7.0", State: "running", DesiredState: "running"}}, err: "runs a Dockmesh image"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			snap := clusterSnapshot{Members: members, Nodes: swarmNodes("n1", "n2", "w1"), Services: svcs, Tasks: tt.tasks}
			got, _, err := clusterHooks([]Hook{{Service: tt.hook, Cmd: []string{"true"}}}, plan, snap)
			if tt.err != "" {
				if !errors.Is(err, ErrHookTask) || !strings.Contains(err.Error(), tt.err) {
					t.Fatalf("err %v, want %q", err, tt.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var ids []string
			for _, h := range got {
				ids = append(ids, h.Hook.Container)
			}
			if !slices.Equal(ids, tt.want) {
				t.Errorf("containers %v, want %v", ids, tt.want)
			}
		})
	}
}

// A volume job's hook only reaches services that mount its volume.
func TestClusterHooksVolumeJob(t *testing.T) {
	snap := clusterSnapshot{
		Members:  []clusterMember{{HostID: "h1", NodeID: "n1"}},
		Nodes:    swarmNodes("n1"),
		Services: []clusterService{{ID: "s1", Name: "app_web", Volumes: []string{"app_data"}}, {ID: "s9", Name: "other_db"}},
		Tasks:    []agents.SwarmTask{{ServiceID: "s9", NodeID: "n1", ContainerID: "c9", State: "running", DesiredState: "running"}},
	}
	plan := &ClusterPlan{ClusterID: "c1", Volumes: []PlanVolume{{Name: "app_data", Class: ClassLocal, Services: []string{"app_web"}, Copies: []PlanCopy{{NodeID: "n1"}}}}}
	if _, _, err := clusterHooks([]Hook{{Service: "other_db", Cmd: []string{"true"}}}, plan, snap); !errors.Is(err, ErrHookTask) || !strings.Contains(err.Error(), "does not mount") {
		t.Fatalf("hook in a service without the volume: %v", err)
	}
}

// A cluster run runs its pre- and post-hooks in the task on each node
// whose copy it archives, through that node's agent; a hook that can't be
// placed fails the run before anything runs.
func TestClusterRunHooks(t *testing.T) {
	svc, facts, root := newClusterTest(t)
	hosts := svc.exec.hosts.(clusterHosts)
	ctx := context.Background()
	in := clusterVolumeJob(root)
	in.PreHooks = []Hook{{Service: "app_web", Cmd: []string{"dump"}}}
	in.PostHooks = []Hook{{Service: "app_web", Cmd: []string{"cleanup"}}}
	job, err := svc.CreateJob(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	run, err := svc.RunNow(ctx, job.ID)
	if err != nil || run.Status != StatusSuccess {
		t.Fatalf("run: %v %+v", err, run)
	}
	for node, want := range map[string][]string{"h1": {"c-s1-n1:dump", "c-s1-n1:cleanup"}, "h2": {"c-s1-n2:dump", "c-s1-n2:cleanup"}} {
		if !slices.Equal(hosts[node].calls, want) {
			t.Errorf("%s ran %v, want %v", node, hosts[node].calls, want)
		}
	}

	facts.snap.Tasks = []agents.SwarmTask{task("n1", true)}
	hosts["h1"].calls, hosts["h2"].calls = nil, nil
	if run, err = svc.RunNow(ctx, job.ID); err != nil || run.Status != StatusSuccess {
		t.Fatalf("run with one task: %v %+v", err, run)
	}
	if len(hosts["h1"].calls) != 2 || len(hosts["h2"].calls) != 0 {
		t.Errorf("hooks ran on %v / %v, want only the node with a running task", hosts["h1"].calls, hosts["h2"].calls)
	}

	facts.snap.Tasks = nil
	hosts["h1"].calls = nil
	if run, err = svc.RunNow(ctx, job.ID); err != nil {
		t.Fatal(err)
	}
	if run.Status != StatusFailed || !strings.Contains(run.Error, "has no running task") {
		t.Fatalf("run without a task: %s %s", run.Status, run.Error)
	}
	if len(hosts["h1"].calls)+len(hosts["h2"].calls) != 0 {
		t.Errorf("hooks ran although one could not be placed: %v %v", hosts["h1"].calls, hosts["h2"].calls)
	}
}
