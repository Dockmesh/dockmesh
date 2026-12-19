package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

func inspectOf(vols map[string]map[string]volumeFact) inspectFn {
	return func(_ context.Context, hostID, name string) (volumeFact, bool, error) {
		f, ok := vols[hostID][name]
		return f, ok, nil
	}
}

// The restore plan picks the pinned node's copy and node by default,
// refuses to guess between copies, and names the services that keep a
// volume busy: on the picked node for a node-local volume, anywhere for
// shared storage.
func TestPlanClusterRestore(t *testing.T) {
	members := []clusterMember{{HostID: "h1", NodeID: "n1"}, {HostID: "h2", NodeID: "n2"}}
	nodes := swarmNodes("n1", "n2", "w1")
	two := []RunCopy{
		{Volume: "app_data", Class: ClassLocal, NodeID: "n1", NodeName: "host-n1", Entry: "volumes/app_data@n1.tar.gz"},
		{Volume: "app_data", Class: ClassLocal, NodeID: "n2", NodeName: "host-n2", Entry: "volumes/app_data@n2.tar.gz"},
	}
	one := two[1:]
	shared := []RunCopy{{Volume: "app_data", Class: ClassShared, NodeID: "n1", Entry: "volumes/app_data.tar.gz"}}
	svc := func(constraints ...string) []clusterService {
		return []clusterService{{ID: "s1", Name: "app_web", Stack: "app", Mode: "replicated", Volumes: []string{"app_data"}, Constraints: constraints}}
	}
	both := map[string]map[string]volumeFact{"h1": {"app_data": {Driver: "local"}}, "h2": {"app_data": {Driver: "local"}}}
	tests := []struct {
		name      string
		copies    []RunCopy
		services  []clusterService
		tasks     []agents.SwarmTask
		vols      map[string]map[string]volumeFact
		choices   []ClusterVolumeChoice
		target    string
		copyNode  string
		node      string
		inUse     bool
		problem   string
		placement bool
		skipped   bool
		err       string
	}{
		{name: "pinned node wins", copies: two, services: svc("node.hostname == host-n2"), vols: both, copyNode: "n2", node: "n2"},
		{name: "pinned by id", copies: two, services: svc("node.id==n1"), vols: both, copyNode: "n1", node: "n1"},
		{name: "two copies, no pin", copies: two, services: svc(), vols: both, problem: "copies from several nodes"},
		{name: "explicit pick", copies: two, services: svc(), vols: both, choices: []ClusterVolumeChoice{{Volume: "app_data", CopyNode: "n1", Node: "n2"}}, copyNode: "n1", node: "n2", placement: true},
		{name: "single copy goes home", copies: one, services: svc(), vols: both, copyNode: "n2", node: "n2", placement: true},
		{name: "running task's node", copies: one, services: svc(), tasks: []agents.SwarmTask{task("n1", true)}, vols: both, copyNode: "n2", node: "n1", inUse: true, placement: true},
		{name: "task on another node doesn't block a local volume", copies: one, services: svc(), tasks: []agents.SwarmTask{task("n1", true)}, vols: both, choices: []ClusterVolumeChoice{{Volume: "app_data", Node: "n2"}}, copyNode: "n2", node: "n2", placement: true},
		{name: "shared volume busy anywhere", copies: shared, services: svc(), tasks: []agents.SwarmTask{task("n2", true)}, vols: map[string]map[string]volumeFact{"h1": {"app_data": nfs}, "h2": {"app_data": nfs}}, choices: []ClusterVolumeChoice{{Volume: "app_data", Node: "n1"}}, copyNode: "n1", node: "n1", inUse: true},
		{name: "shared volume missing on the node", copies: shared, services: svc(), vols: map[string]map[string]volumeFact{"h2": {"app_data": nfs}}, choices: []ClusterVolumeChoice{{Volume: "app_data", Node: "n1"}}, copyNode: "n1", node: "n1", problem: "does not exist on node host-n1"},
		{name: "local volume with options missing", copies: one, services: svc("node.hostname==host-n1"), vols: map[string]map[string]volumeFact{"h2": {"app_data": {Driver: "local", Options: map[string]string{"type": "none", "device": "/srv/x", "o": "bind"}}}}, copyNode: "n2", node: "n1", problem: "needs driver options"},
		{name: "node without agent", copies: one, services: svc(), vols: both, choices: []ClusterVolumeChoice{{Volume: "app_data", Node: "w1"}}, err: "has no Dockmesh agent"},
		{name: "unknown copy", copies: one, services: svc(), vols: both, choices: []ClusterVolumeChoice{{Volume: "app_data", CopyNode: "n1"}}, err: "no copy of app_data from node host-n1"},
		{name: "unknown volume", copies: one, services: svc(), vols: both, choices: []ClusterVolumeChoice{{Volume: "other"}}, err: "holds no volume other"},
		{name: "fixed name as another stack", copies: []RunCopy{{Volume: "fixed", Class: ClassLocal, NodeID: "n1", Entry: "volumes/fixed@n1.tar.gz"}}, vols: both, target: "copy", skipped: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			snap := clusterSnapshot{Members: members, Nodes: nodes, Services: tt.services, Tasks: tt.tasks}
			target := tt.target
			if target == "" {
				target = "app"
			}
			plan, err := planClusterRestore(context.Background(), "c1", "app", target, true, tt.copies, snap, tt.choices, inspectOf(tt.vols))
			if tt.err != "" {
				if !errors.Is(err, ErrRestoreChoice) || !strings.Contains(err.Error(), tt.err) {
					t.Fatalf("err %v, want %q", err, tt.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(plan.Nodes) != 2 {
				t.Errorf("nodes %+v: only nodes with an agent can receive a volume", plan.Nodes)
			}
			v := plan.Volumes[0]
			if tt.skipped {
				if v.Skipped == "" {
					t.Fatalf("fixed-name volume not skipped: %+v", v)
				}
				return
			}
			if tt.problem != "" {
				if !strings.Contains(v.Problem, tt.problem) {
					t.Fatalf("problem %q, want %q", v.Problem, tt.problem)
				}
				if tt.node == "" {
					return
				}
			} else if v.Problem != "" {
				t.Fatalf("unexpected problem %q", v.Problem)
			}
			if v.CopyNode != tt.copyNode || v.Node != tt.node {
				t.Errorf("copy %q node %q, want %q %q", v.CopyNode, v.Node, tt.copyNode, tt.node)
			}
			if got := len(v.InUse) > 0; got != tt.inUse {
				t.Errorf("in use %v, want %v", v.InUse, tt.inUse)
			}
			if got := v.Placement != ""; got != tt.placement {
				t.Errorf("placement %q, want %v", v.Placement, tt.placement)
			}
			if tt.placement && !strings.Contains(v.Placement, "node.hostname == "+v.NodeName) {
				t.Errorf("placement %q lacks the constraint", v.Placement)
			}
		})
	}
}

// A cluster run restores the picked copy onto the picked node, creates a
// missing node-local volume first, and refuses while a task uses it.
func TestRestoreClusterRun(t *testing.T) {
	svc, facts, root := newClusterTest(t)
	ctx := context.Background()
	job, err := svc.CreateJob(ctx, clusterVolumeJob(root))
	if err != nil {
		t.Fatal(err)
	}
	run, err := svc.RunNow(ctx, job.ID)
	if err != nil || run.Status != StatusSuccess {
		t.Fatalf("run: %v %+v", err, run)
	}
	h1 := newImportHost(&fakeHost{})
	h2 := newImportHost(&fakeHost{})
	svc.SetHostResolver(clusterHosts2{"h1": h1, "h2": h2})

	pick := []ClusterVolumeChoice{{Volume: "app_data", CopyNode: "n2", Node: "n1"}}
	if _, err = svc.Restore(ctx, run.ID, RestoreOptions{Replace: true, Cluster: pick}); !errors.As(err, new(*ServiceInUseError)) {
		t.Fatalf("restore under a running task: %v", err)
	}
	if !strings.Contains(err.Error(), "Scale service app_web to 0 first") {
		t.Errorf("message %q", err)
	}
	if len(h1.imported) != 0 {
		t.Fatal("a refused restore wrote data")
	}

	facts.snap.Tasks = nil
	facts.snap.Services[0].Stack = "app"
	delete(facts.vols["h1"], "app_data")
	var locked []string
	report, err := svc.Restore(ctx, run.ID, RestoreOptions{Replace: true, Cluster: pick, LockStack: func(c, s string) (func(), error) {
		locked = append(locked, c+"/"+s)
		return func() {}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(h2.imported) != 0 {
		t.Errorf("copy restored on its old node too: %v", h2.imported)
	}
	if files := untarGz(t, h1.imported["app_data"]); files["node.txt"] != "two" {
		t.Errorf("node n1 got %q, want the copy of n2", files["node.txt"])
	}
	if len(facts.created) != 1 || facts.created[0] != "h1/app_data" {
		t.Errorf("volumes created %v", facts.created)
	}
	if len(report.Copies) != 1 || !report.Copies[0].Created || report.Copies[0].From != "n2" || report.ClusterID != "c1" {
		t.Errorf("report %+v", report)
	}
	if len(locked) != 1 || locked[0] != "c1/app" {
		t.Errorf("locked %v, want the stack of the service that mounts the volume", locked)
	}
	if len(report.Warnings) == 0 || !strings.Contains(report.Warnings[0], "Pin it to host-n1") {
		t.Errorf("warnings %v", report.Warnings)
	}
}

// clusterHosts2 resolves member hosts to import fakes.
type clusterHosts2 map[string]*importHost

func (c clusterHosts2) Pick(id string) (hostBackupTarget, error) {
	h, ok := c[id]
	if !ok {
		return nil, errors.New("unknown host " + id)
	}
	return h, nil
}

func untarGz(t *testing.T, b []byte) map[string]string {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	out := map[string]string{}
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(tr)
		out[hdr.Name] = string(body)
	}
}

// A cluster stack run restores the stack's files on the server and each
// volume's picked copy on its node; the format-2 manifest is read like a
// host stack's.
func TestRestoreClusterStackRun(t *testing.T) {
	svc, facts, root := newClusterTest(t)
	mgr, err := stacks.NewManager(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	svc.stacks = mgr
	svc.exec.stacks = mgr
	compose := "services:\n  web:\n    image: nginx\n    volumes: [data:/d]\nvolumes:\n  data: {}\n"
	if _, err := mgr.Create("app", compose, ""); err != nil {
		t.Fatal(err)
	}
	facts.snap.Services[0].Stack = "app"
	facts.snap.Services[0].Constraints = []string{"node.hostname == host-n1"}
	ctx := context.Background()
	in := clusterVolumeJob(root)
	in.Name = "swarm-stack"
	in.Sources = []Source{{Type: "stack", Name: "app"}}
	job, err := svc.CreateJob(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	run, err := svc.RunNow(ctx, job.ID)
	if err != nil || run.Status != StatusSuccess {
		t.Fatalf("run: %v %+v", err, run)
	}
	if _, err := mgr.Update("app", "services: {}\n", ""); err != nil {
		t.Fatal(err)
	}
	facts.snap.Tasks = nil
	h1, h2 := newImportHost(&fakeHost{}), newImportHost(&fakeHost{})
	svc.SetHostResolver(clusterHosts2{"h1": h1, "h2": h2})

	report, err := svc.Restore(ctx, run.ID, RestoreOptions{Replace: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := untarGz(t, h1.imported["app_data"]); got["node.txt"] != "one" {
		t.Errorf("pinned node n1 got %q, want its own copy", got["node.txt"])
	}
	if len(h2.imported) != 0 {
		t.Errorf("unpinned node got %v", h2.imported)
	}
	if report.StackName != "app" || len(report.Warnings) != 0 {
		t.Errorf("report %+v", report)
	}
	st, err := mgr.Get("app")
	if err != nil || st.Compose != compose {
		t.Errorf("compose after restore %q, %v", st.Compose, err)
	}
}
