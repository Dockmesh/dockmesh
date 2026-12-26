package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/host"
)

// fakeCluster serves a cluster snapshot and the volumes of its member
// hosts. after, when set, is the snapshot every read after the first gets.
type fakeCluster struct {
	snap    clusterSnapshot
	after   *clusterSnapshot
	reads   int
	vols    map[string]map[string]volumeFact
	offline map[string]error
	readErr error
	asked   []string
	created []string
}

func (f *fakeCluster) Snapshot(context.Context, string, string) (clusterSnapshot, error) {
	f.reads++
	if f.readErr != nil {
		return clusterSnapshot{}, f.readErr
	}
	if f.after != nil && f.reads > 1 {
		return *f.after, nil
	}
	return f.snap, nil
}

func (f *fakeCluster) Volume(_ context.Context, hostID, name string) (volumeFact, error) {
	f.asked = append(f.asked, hostID+"/"+name)
	if err := f.offline[hostID]; err != nil {
		return volumeFact{}, err
	}
	v, ok := f.vols[hostID][name]
	if !ok {
		return volumeFact{}, errVolumeAbsent
	}
	return v, nil
}

func (f *fakeCluster) CreateVolume(_ context.Context, hostID, name, driver string, labels map[string]string) error {
	if f.vols == nil {
		f.vols = map[string]map[string]volumeFact{}
	}
	if f.vols[hostID] == nil {
		f.vols[hostID] = map[string]volumeFact{}
	}
	f.vols[hostID][name] = volumeFact{Driver: driver}
	f.created = append(f.created, hostID+"/"+name)
	return nil
}

func swarmNodes(ids ...string) []agents.SwarmNode {
	out := make([]agents.SwarmNode, 0, len(ids))
	for _, id := range ids {
		out = append(out, agents.SwarmNode{ID: id, Hostname: "host-" + id})
	}
	return out
}

// task is a task of service s1 on node.
func task(node string, running bool) agents.SwarmTask {
	t := agents.SwarmTask{ServiceID: "s1", NodeID: node, ContainerID: "c-s1-" + node, State: "shutdown", DesiredState: "shutdown"}
	if running {
		t.State, t.DesiredState = "running", "running"
	}
	return t
}

var nfs = volumeFact{Driver: "local", Options: map[string]string{"type": "nfs", "o": "addr=10.0.0.1", "device": ":/export"}}

// The plan reads a node-local volume on every node that has it, shared
// storage once through a node that runs a task, and refuses to plan around
// data it can't reach.
func TestPlanCluster(t *testing.T) {
	members := []clusterMember{{HostID: "h1", NodeID: "n1"}, {HostID: "h2", NodeID: "n2"}, {HostID: "h3", NodeID: "n3"}}
	base := func(tasks ...agents.SwarmTask) clusterSnapshot {
		return clusterSnapshot{
			Members:  members,
			Nodes:    swarmNodes("n1", "n2", "n3", "w1"),
			Services: []clusterService{{ID: "s1", Name: "app_web", Mode: "replicated", Volumes: []string{"app_data"}}},
			Tasks:    tasks,
		}
	}
	type copyAt struct{ node, entry string }
	tests := []struct {
		name     string
		snap     clusterSnapshot
		vols     map[string]map[string]volumeFact
		offline  map[string]error
		spec     volumeSpec
		shared   []string
		class    string
		copies   []copyAt
		blockers []string
		warn     string
	}{
		{
			name:   "local on one node",
			snap:   base(task("n2", true)),
			vols:   map[string]map[string]volumeFact{"h2": {"app_data": {Driver: "local"}}},
			spec:   volumeSpec{Name: "app_data"},
			class:  ClassLocal,
			copies: []copyAt{{"n2", "volumes/app_data@n2.tar.gz"}},
		},
		{
			name:   "local on two nodes",
			snap:   base(task("n1", true), task("n3", true)),
			vols:   map[string]map[string]volumeFact{"h1": {"app_data": {Driver: "local"}}, "h3": {"app_data": {Driver: "local"}}},
			spec:   volumeSpec{Name: "app_data"},
			class:  ClassLocal,
			copies: []copyAt{{"n1", "volumes/app_data@n1.tar.gz"}, {"n3", "volumes/app_data@n3.tar.gz"}},
			warn:   "each node has its own copy (2 copies)",
		},
		{
			name:   "nfs once, through the running task",
			snap:   base(task("n1", false), task("n2", true)),
			vols:   map[string]map[string]volumeFact{"h1": {"app_data": nfs}, "h2": {"app_data": nfs}, "h3": {"app_data": nfs}},
			spec:   volumeSpec{Name: "app_data", Driver: "local", DriverOpts: nfs.Options},
			class:  ClassShared,
			copies: []copyAt{{"n2", "volumes/app_data.tar.gz"}},
		},
		{
			name:   "plugin driver is shared",
			snap:   base(task("n3", true)),
			vols:   map[string]map[string]volumeFact{"h3": {"app_data": {Driver: "rexray/ebs"}}},
			spec:   volumeSpec{Name: "app_data"},
			class:  ClassShared,
			copies: []copyAt{{"n3", "volumes/app_data.tar.gz"}},
		},
		{
			name:   "treated as shared by the job",
			snap:   base(task("n1", true)),
			vols:   map[string]map[string]volumeFact{"h1": {"app_data": {Driver: "local"}}, "h2": {"app_data": {Driver: "local"}}},
			spec:   volumeSpec{Name: "app_data"},
			shared: []string{"app_data"},
			class:  ClassShared,
			copies: []copyAt{{"n1", "volumes/app_data.tar.gz"}},
		},
		{
			name: "nfs with different options per node",
			snap: base(task("n1", true)),
			vols: map[string]map[string]volumeFact{
				"h1": {"app_data": nfs},
				"h2": {"app_data": {Driver: "local", Options: map[string]string{"type": "nfs", "o": "addr=10.0.0.2", "device": ":/export"}}},
			},
			spec:   volumeSpec{Name: "app_data"},
			class:  ClassLocal,
			copies: []copyAt{{"n1", "volumes/app_data@n1.tar.gz"}, {"n2", "volumes/app_data@n2.tar.gz"}},
			warn:   "different driver options",
		},
		{
			name:     "a task ran on a node without agent",
			snap:     base(task("n1", false), task("w1", true)),
			vols:     map[string]map[string]volumeFact{"h1": {"app_data": {Driver: "local"}}},
			spec:     volumeSpec{Name: "app_data"},
			class:    ClassLocal,
			copies:   []copyAt{{"n1", "volumes/app_data@n1.tar.gz"}},
			blockers: []string{BlockNodeWithoutAgent + "@w1"},
		},
		{
			name:     "shared, only on a node without agent",
			snap:     base(task("w1", true)),
			spec:     volumeSpec{Name: "app_data", Driver: "local", DriverOpts: nfs.Options},
			class:    ClassShared,
			blockers: []string{BlockNodeWithoutAgent + "@w1"},
		},
		{
			name:     "the agent of a node with a task is offline",
			snap:     base(task("n2", true)),
			offline:  map[string]error{"h2": errors.New("agent offline")},
			spec:     volumeSpec{Name: "app_data"},
			class:    ClassLocal,
			blockers: []string{BlockAgentOffline + "@n2"},
		},
		{
			name:     "never created",
			snap:     base(),
			spec:     volumeSpec{Name: "app_data"},
			class:    ClassLocal,
			blockers: []string{BlockVolumeMissing + "@"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			facts := &fakeCluster{snap: tt.snap, vols: tt.vols, offline: tt.offline}
			plan, _, err := planCluster(context.Background(), facts, "c1", "app", []volumeSpec{tt.spec}, tt.shared, false)
			if err != nil {
				t.Fatal(err)
			}
			pv := plan.Volumes[0]
			if pv.Class != tt.class {
				t.Errorf("class %s, want %s", pv.Class, tt.class)
			}
			var got []copyAt
			for _, c := range pv.Copies {
				got = append(got, copyAt{c.NodeID, c.Entry})
			}
			if !slices.Equal(got, tt.copies) {
				t.Errorf("copies %v, want %v", got, tt.copies)
			}
			var blocked []string
			for _, b := range plan.Blockers {
				blocked = append(blocked, b.Code+"@"+b.NodeID)
			}
			if !slices.Equal(blocked, tt.blockers) {
				t.Errorf("blockers %v, want %v", blocked, tt.blockers)
			}
			joined := strings.Join(plan.Warnings, " | ")
			if tt.warn == "" && joined != "" || !strings.Contains(joined, tt.warn) {
				t.Errorf("warnings %q, want %q", joined, tt.warn)
			}
		})
	}
}

// Stack volumes get the names Swarm gives them, with the driver the
// compose file declares.
func TestStackVolumeSpecs(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "app")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	file := `services:
  web:
    image: nginx
    volumes: [data:/d, files:/f, ext:/e]
volumes:
  data: {}
  files:
    driver_opts: {type: nfs, o: "addr=10.0.0.1", device: ":/export"}
  ext:
    external: true
    name: shared_ext
`
	if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(file), 0o644); err != nil {
		t.Fatal(err)
	}
	specs, err := stackVolumeSpecs(context.Background(), dir, "app", stackEnv{})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, s := range specs {
		names = append(names, s.Name)
		if s.Name == "app_files" && !agents.SharedVolumeDriver(s.Driver, s.DriverOpts) {
			t.Errorf("app_files not shared: %+v", s)
		}
		if s.Name == "app_data" && agents.SharedVolumeDriver(s.Driver, s.DriverOpts) {
			t.Errorf("app_data shared: %+v", s)
		}
	}
	if want := []string{"app_data", "app_files", "shared_ext"}; !slices.Equal(names, want) {
		t.Errorf("names %v, want %v", names, want)
	}
}

// clusterHosts resolves every member host to its own fake.
type clusterHosts map[string]*fakeHost

func (c clusterHosts) Pick(id string) (hostBackupTarget, error) {
	h, ok := c[id]
	if !ok {
		return nil, errors.New("unknown host " + id)
	}
	return h, nil
}

func (clusterHosts) OwnVolumes(context.Context, string) (host.OwnVolumes, error) {
	return host.FindOwnVolumes("fake", hookContainers), nil
}

func clusterVolumeJob(root string) JobInput {
	return JobInput{
		Name: "swarm-data", ClusterID: "c1", TargetType: "local", TargetConfig: map[string]any{"path": root},
		Sources: []Source{{Type: "volume", Name: "app_data"}}, Enabled: true,
	}
}

func newClusterTest(t *testing.T) (*Service, *fakeCluster, string) {
	t.Helper()
	svc, _, root := newExecTest(t, false)
	svc.SetHostResolver(clusterHosts{
		"h1": {volumes: map[string][]byte{"app_data": tarGz(t, map[string]string{"node.txt": "one"})}},
		"h2": {volumes: map[string][]byte{"app_data": tarGz(t, map[string]string{"node.txt": "two"})}},
	})
	facts := &fakeCluster{
		snap: clusterSnapshot{
			Members:  []clusterMember{{HostID: "h1", NodeID: "n1"}, {HostID: "h2", NodeID: "n2"}},
			Nodes:    swarmNodes("n1", "n2", "n3"),
			Services: []clusterService{{ID: "s1", Name: "app_web", Mode: "replicated", Volumes: []string{"app_data"}}},
			Tasks:    []agents.SwarmTask{task("n1", true), task("n2", true)},
		},
		vols: map[string]map[string]volumeFact{"h1": {"app_data": {Driver: "local"}}, "h2": {"app_data": {Driver: "local"}}},
	}
	svc.SetClusterFacts(facts)
	return svc, facts, root
}

// readArchive returns the entries of a plain cluster archive by name.
func readArchive(t *testing.T, path string) map[string][]byte {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	return readTarGz(t, f)
}

// readTarGz returns the entries of a tar.gz stream by name.
func readTarGz(t *testing.T, r io.Reader) map[string][]byte {
	t.Helper()
	gz, err := gzip.NewReader(r)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	out := map[string][]byte{}
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(tr)
		out[hdr.Name] = b
	}
}

// A cluster run archives each node's copy under its node id, records the
// copies with size and hash, and passes verify.
func TestClusterRunArchivesEveryCopy(t *testing.T) {
	svc, _, root := newClusterTest(t)
	ctx := context.Background()
	job, err := svc.CreateJob(ctx, clusterVolumeJob(root))
	if err != nil {
		t.Fatal(err)
	}
	if job.ClusterID != "c1" || job.HostID != "" {
		t.Fatalf("job placement: host %q cluster %q", job.HostID, job.ClusterID)
	}
	run, err := svc.RunNow(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != StatusSuccess || run.ClusterID != "c1" || run.HostID != "" {
		t.Fatalf("run: status %s cluster %q host %q err %s", run.Status, run.ClusterID, run.HostID, run.Error)
	}
	entries := readArchive(t, filepath.Join(root, run.TargetPath))
	m, err := readClusterManifest(bytes.NewReader(entries[stackManifestName]))
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Volumes) != 1 || len(m.Volumes[0].Copies) != 2 || m.Volumes[0].Class != ClassLocal {
		t.Fatalf("manifest volumes: %+v", m.Volumes)
	}
	for _, e := range []string{"volumes/app_data@n1.tar.gz", "volumes/app_data@n2.tar.gz"} {
		if len(entries[e]) == 0 {
			t.Errorf("archive lacks %s; has %v", e, slices.Sorted(func(yield func(string) bool) {
				for k := range entries {
					if !yield(k) {
						return
					}
				}
			}))
		}
	}
	got, err := svc.GetRun(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Copies) != 2 {
		t.Fatalf("run copies %+v", got.Copies)
	}
	for _, c := range got.Copies {
		if c.SizeBytes != int64(len(entries[c.Entry])) || c.SHA256 != sha256Hex(entries[c.Entry]) || c.NodeName == "" || c.HostID == "" {
			t.Errorf("copy %+v does not match its entry (%d bytes)", c, len(entries[c.Entry]))
		}
	}
	res, err := svc.VerifyRun(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Passed {
		t.Fatalf("verify: %+v", res.Checks)
	}
	if _, err := svc.Restore(ctx, run.ID, RestoreOptions{}); !errors.Is(err, ErrRestoreChoice) {
		t.Fatalf("restore of two copies without a pick: %v", err)
	}
}

// A copy on a node without agent fails the run before anything is
// written and raises a notice, which resolves once the node has an agent.
func TestClusterRunNodeWithoutAgent(t *testing.T) {
	svc, facts, root := newClusterTest(t)
	ctx := context.Background()
	facts.snap.Tasks = append(facts.snap.Tasks, task("n3", true))
	job, err := svc.CreateJob(ctx, clusterVolumeJob(root))
	if err != nil {
		t.Fatal(err)
	}
	run, err := svc.RunNow(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != StatusFailed || !strings.Contains(run.Error, "node host-n3, which has no Dockmesh agent") {
		t.Fatalf("run: %s %s", run.Status, run.Error)
	}
	if got := archives(t, root); len(got) != 0 {
		t.Fatalf("archives written: %v", got)
	}
	key := nodeAgentNoticeKey("c1", "n3")
	if !noticeOpen(t, svc, key) {
		t.Fatal("no notice for the node without agent")
	}

	facts.snap.Members = append(facts.snap.Members, clusterMember{HostID: "h3", NodeID: "n3"})
	facts.vols["h3"] = map[string]volumeFact{"app_data": {Driver: "local"}}
	svc.SetHostResolver(clusterHosts{
		"h1": {volumes: map[string][]byte{"app_data": tarGz(t, map[string]string{"a": "1"})}},
		"h2": {volumes: map[string][]byte{"app_data": tarGz(t, map[string]string{"a": "2"})}},
		"h3": {volumes: map[string][]byte{"app_data": tarGz(t, map[string]string{"a": "3"})}},
	})
	run, err = svc.RunNow(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != StatusSuccess {
		t.Fatalf("run with the agent installed: %s %s", run.Status, run.Error)
	}
	if noticeOpen(t, svc, key) {
		t.Fatal("notice still open once the node has an agent")
	}
}

func noticeOpen(t *testing.T, svc *Service, key string) bool {
	t.Helper()
	open, err := svc.notices.Open(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range open {
		if n.Key == key {
			return true
		}
	}
	return false
}

// A task that moved to a node without an archived copy during the run
// leaves the run a success with a warning naming both nodes.
func TestClusterRunTaskMoved(t *testing.T) {
	svc, facts, root := newClusterTest(t)
	ctx := context.Background()
	after := facts.snap
	after.Tasks = []agents.SwarmTask{task("n1", true), task("n2", false), task("n3", true)}
	facts.after = &after
	job, err := svc.CreateJob(ctx, clusterVolumeJob(root))
	if err != nil {
		t.Fatal(err)
	}
	run, err := svc.RunNow(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != StatusSuccessWithWarnings || !strings.Contains(run.Error, "moved to node host-n3") {
		t.Fatalf("run: %s %q", run.Status, run.Error)
	}
	if !run.Restorable() {
		t.Fatal("the archive of a run with a moved task must stay")
	}
}

// Verify fails a cluster archive that lacks a copy its manifest lists.
func TestVerifyClusterArchiveMissingCopy(t *testing.T) {
	plan := &ClusterPlan{ClusterID: "c1", Volumes: []PlanVolume{{Name: "v", Class: ClassLocal, Copies: []PlanCopy{
		{NodeID: "n1", HostID: "h1", Entry: "volumes/v@n1.tar.gz"},
		{NodeID: "n2", HostID: "h2", Entry: "volumes/v@n2.tar.gz"},
	}}}}
	hosts := clusterHosts{"h1": {volumes: map[string][]byte{"v": tarGz(t, map[string]string{"x": "1"})}}}
	pick := func(id string) (volumeTarSource, error) { return hosts.Pick(id) }
	var buf bytes.Buffer
	_, err := tarCluster(context.Background(), plan, pick, nil, "", nil, &buf)
	if err == nil || !strings.Contains(err.Error(), "node") {
		t.Fatalf("a copy on an unknown host must fail the archive: %v", err)
	}

	plan.Volumes[0].Copies = plan.Volumes[0].Copies[:1]
	buf.Reset()
	if _, err := tarCluster(context.Background(), plan, pick, nil, "", nil, &buf); err != nil {
		t.Fatal(err)
	}
	res := &VerifyResult{Passed: true}
	verifyClusterArchive(res, bytes.NewReader(buf.Bytes()), false)
	if !res.Passed {
		t.Fatalf("intact archive failed: %+v", res.Checks)
	}
	plan.Volumes[0].Copies = append(plan.Volumes[0].Copies, PlanCopy{NodeID: "n2", Entry: "volumes/v@n2.tar.gz"})
	raw := rewriteManifest(t, buf.Bytes(), manifestOf(plan))
	res = &VerifyResult{Passed: true}
	verifyClusterArchive(res, bytes.NewReader(raw), false)
	if res.Passed {
		t.Fatal("archive without a listed copy passed verify")
	}
}

// rewriteManifest replaces the manifest of a cluster archive.
func rewriteManifest(t *testing.T, archive []byte, m clusterManifest) []byte {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	var out bytes.Buffer
	ogz := gzip.NewWriter(&out)
	tw := tar.NewWriter(ogz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(tr)
		if hdr.Name == stackManifestName {
			if body, err = json.Marshal(m); err != nil {
				t.Fatal(err)
			}
			hdr.Size = int64(len(body))
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	_ = tw.Close()
	_ = ogz.Close()
	return out.Bytes()
}

// Cluster jobs refuse hooks, a host and system sources, can't move
// between a host and a cluster, and only they take shared volumes.
func TestClusterJobRules(t *testing.T) {
	svc, _, root := newClusterTest(t)
	ctx := context.Background()
	bad := []func(*JobInput){
		func(in *JobInput) { in.PreHooks = []Hook{{Container: "db", Cmd: []string{"true"}}} },
		func(in *JobInput) { in.HostID = "h1" },
		func(in *JobInput) { in.Sources = []Source{{Type: "system", Name: "system"}} },
		func(in *JobInput) { in.SharedVolumes = []string{"../x"} },
		func(in *JobInput) { in.ClusterID = ""; in.HostID = "h1"; in.SharedVolumes = []string{"app_data"} },
	}
	for i, mut := range bad {
		in := clusterVolumeJob(root)
		in.Name = "bad-" + itoa(int64(i))
		mut(&in)
		if _, err := svc.CreateJob(ctx, in); err == nil {
			t.Errorf("case %d saved: %+v", i, in)
		}
	}
	job, err := svc.CreateJob(ctx, clusterVolumeJob(root))
	if err != nil {
		t.Fatal(err)
	}
	in := clusterVolumeJob(root)
	in.ClusterID, in.HostID = "", "h1"
	if _, err := svc.UpdateJob(ctx, job.ID, in); !errors.Is(err, ErrJobKindChanged) {
		t.Fatalf("moving a cluster job to a host: %v", err)
	}
	host, err := svc.CreateJob(ctx, volumeJob("host-job", root))
	if err != nil {
		t.Fatal(err)
	}
	if host.ClusterID != "" || host.SharedVolumes == nil {
		t.Fatalf("host job: cluster %q shared %v", host.ClusterID, host.SharedVolumes)
	}
	moved := volumeJob("host-job", root)
	moved.HostID, moved.ClusterID = "", "c1"
	if _, err := svc.UpdateJob(ctx, host.ID, moved); !errors.Is(err, ErrJobKindChanged) {
		t.Fatalf("moving a host job to a cluster: %v", err)
	}
}

// A cluster volume job only reaches volumes a service of the cluster
// mounts: another volume on a member host is refused without asking any
// host whether it exists, so the answer is the same either way.
func TestClusterVolumeJobNeedsAServiceMount(t *testing.T) {
	svc, facts, root := newClusterTest(t)
	ctx := context.Background()
	facts.vols["h1"]["billing_db"] = volumeFact{Driver: "local"}
	in := clusterVolumeJob(root)
	for _, name := range []string{"billing_db", "nowhere"} {
		in.Name, in.Sources = "job-"+name, []Source{{Type: "volume", Name: name}}
		plan, err := svc.PreviewCluster(ctx, in)
		if err != nil {
			t.Fatal(err)
		}
		if len(plan.Blockers) != 1 || plan.Blockers[0].Code != BlockVolumeMissing || len(plan.Volumes[0].Copies) != 0 {
			t.Fatalf("%s: %+v", name, plan)
		}
		if want := "volume " + name + " is not used by any service on cluster c1"; plan.Blockers[0].Message != want {
			t.Errorf("message %q, want %q", plan.Blockers[0].Message, want)
		}
		job, err := svc.CreateJob(ctx, in)
		if err != nil {
			t.Fatal(err)
		}
		run, err := svc.RunNow(ctx, job.ID)
		if err != nil {
			t.Fatal(err)
		}
		if run.Status != StatusFailed {
			t.Fatalf("%s: run %s", name, run.Status)
		}
	}
	for _, a := range facts.asked {
		if strings.HasSuffix(a, "/billing_db") || strings.HasSuffix(a, "/nowhere") {
			t.Errorf("host asked for an unmounted volume: %s", a)
		}
	}
	if got := archives(t, root); len(got) != 0 {
		t.Fatalf("archives written: %v", got)
	}
}
