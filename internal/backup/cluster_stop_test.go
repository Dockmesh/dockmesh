package backup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/clusters"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

// fakeScaler scales the services of a fakeCluster: tasks of a service at 0
// are shut down, a scale-up starts tasks with new container ids.
type fakeScaler struct {
	facts   *fakeCluster
	calls   []string
	failUp  int
	lockErr error
	held    bool
	// stuck leaves the tasks running when a service is scaled to 0.
	stuck bool
}

func (f *fakeScaler) LockStack(string, string) (func(), error) {
	if f.lockErr != nil {
		return nil, f.lockErr
	}
	f.held = true
	return func() { f.held = false }, nil
}

func (f *fakeScaler) ScaleService(_ context.Context, _, _, service string, n uint64, by string) error {
	f.calls = append(f.calls, fmt.Sprintf("%s=%d", service, n))
	if !strings.HasPrefix(by, "backup job ") {
		return fmt.Errorf("actor %q", by)
	}
	if n > 0 && f.failUp > 0 {
		f.failUp--
		return errors.New("manager unreachable")
	}
	snap := &f.facts.snap
	for i, s := range snap.Services {
		if s.Name != service {
			continue
		}
		snap.Services[i].Replicas = &n
		for j, tk := range snap.Tasks {
			if tk.ServiceID != s.ID {
				continue
			}
			if n == 0 && f.stuck {
				continue
			}
			if n == 0 {
				snap.Tasks[j].State, snap.Tasks[j].DesiredState = "shutdown", "shutdown"
			} else {
				snap.Tasks[j].State, snap.Tasks[j].DesiredState = "running", "running"
				snap.Tasks[j].ContainerID = "new-" + tk.NodeID
			}
		}
	}
	return nil
}

func replicas(n uint64) *uint64 { return &n }

// newStopTest sets up a cluster stack job "app" with the stop option whose
// service app_web runs 2 replicas on n1 and n2.
func newStopTest(t *testing.T) (*Service, *fakeCluster, *fakeScaler, JobInput) {
	t.Helper()
	oldPoll, oldTask, oldBack, oldLock := stopPoll, stopTaskWait, scaleBackWait, stopLockWait
	stopPoll, stopTaskWait, scaleBackWait, stopLockWait = time.Millisecond, 200*time.Millisecond, time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() { stopPoll, stopTaskWait, scaleBackWait, stopLockWait = oldPoll, oldTask, oldBack, oldLock })
	svc, facts, root := newClusterTest(t)
	mgr, err := stacks.NewManager(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	svc.stacks = mgr
	svc.exec.stacks = mgr
	if _, err := mgr.Create("app", "services:\n  web:\n    image: nginx\n    volumes: [data:/d]\nvolumes:\n  data: {}\n", ""); err != nil {
		t.Fatal(err)
	}
	facts.snap.Services[0].Stack = "app"
	facts.snap.Services[0].Replicas = replicas(2)
	sc := &fakeScaler{facts: facts}
	svc.SetStackScaler(sc)
	in := clusterVolumeJob(root)
	in.Name = "swarm-stack"
	in.Sources = []Source{{Type: "stack", Name: "app"}}
	in.StopServices = true
	return svc, facts, sc, in
}

// stopRows returns the scale rows of a run, one line per service.
func stopRows(t *testing.T, svc *Service, runID int64) []string {
	t.Helper()
	rows, err := svc.exec.db.Query(`SELECT service, replicas, pending, restored_at IS NOT NULL FROM backup_run_scaled WHERE run_id = ? ORDER BY service`, runID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		var n, pending int
		var restored bool
		if err := rows.Scan(&name, &n, &pending, &restored); err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("%s=%d pending=%d restored=%v", name, n, pending, restored))
	}
	return out
}

// The stop option scales the stack's services to 0 after the pre-hooks,
// reads the volumes while they are down, scales them back to their count
// and runs the post-hooks in the new tasks.
func TestClusterRunStopServices(t *testing.T) {
	svc, _, sc, in := newStopTest(t)
	hosts := svc.exec.hosts.(clusterHosts)
	for _, id := range []string{"h1", "h2"} {
		hosts[id].onTar = func() {
			if !slices.Equal(sc.calls, []string{"app_web=0"}) || !sc.held {
				t.Errorf("volume read with scale calls %v, lock held %v", sc.calls, sc.held)
			}
		}
	}
	in.PreHooks = []Hook{{Service: "web", Cmd: []string{"dump"}}}
	in.PostHooks = []Hook{{Service: "web", Cmd: []string{"cleanup"}}}
	ctx := context.Background()
	job, err := svc.CreateJob(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if !job.StopServices {
		t.Fatal("stop_services not saved")
	}
	run, err := svc.RunNow(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != StatusSuccess {
		t.Fatalf("run: %s %s", run.Status, run.Error)
	}
	if want := []string{"app_web=0", "app_web=2"}; !slices.Equal(sc.calls, want) {
		t.Errorf("scale calls %v, want %v", sc.calls, want)
	}
	if sc.held {
		t.Error("stack lock still held after the run")
	}
	for node, want := range map[string][]string{"h1": {"c-s1-n1:dump", "new-n1:cleanup"}, "h2": {"c-s1-n2:dump", "new-n2:cleanup"}} {
		if !slices.Equal(hosts[node].calls, want) {
			t.Errorf("%s ran %v, want %v", node, hosts[node].calls, want)
		}
	}
	if got := stopRows(t, svc, run.ID); !slices.Equal(got, []string{"app_web=2 pending=0 restored=true"}) {
		t.Errorf("scale rows %v", got)
	}
}

// Services that can't be scaled to 0, a busy stack and tasks that don't
// stop fail the run; everything stopped is scaled back.
func TestClusterRunStopServicesRefused(t *testing.T) {
	tests := []struct {
		name      string
		setup     func(*fakeCluster, *fakeScaler)
		err       string
		wantCalls []string
	}{
		{name: "global service", setup: func(f *fakeCluster, _ *fakeScaler) { f.snap.Services[0].Mode = "global" }, err: "runs in global mode"},
		{name: "stack busy", setup: func(_ *fakeCluster, s *fakeScaler) { s.lockErr = errors.New("stack app is busy: deploy") }, err: "stack app is busy"},
		{name: "tasks keep running", setup: func(_ *fakeCluster, s *fakeScaler) { s.stuck = true }, err: "the tasks did not stop", wantCalls: []string{"app_web=0", "app_web=2"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc, facts, sc, in := newStopTest(t)
			ctx := context.Background()
			job, err := svc.CreateJob(ctx, in)
			if err != nil {
				t.Fatal(err)
			}
			tt.setup(facts, sc)
			run, err := svc.RunNow(ctx, job.ID)
			if err != nil {
				t.Fatal(err)
			}
			if run.Status != StatusFailed || !strings.Contains(run.Error, tt.err) {
				t.Fatalf("run: %s %q, want failed with %q", run.Status, run.Error, tt.err)
			}
			if !slices.Equal(sc.calls, tt.wantCalls) {
				t.Errorf("scale calls %v, want %v", sc.calls, tt.wantCalls)
			}
			if got := archives(t, in.TargetConfig.(map[string]any)["path"].(string)); len(got) != 0 {
				t.Errorf("a refused run left %v", got)
			}
		})
	}
}

// A scale-back that keeps failing leaves the run a success with warnings,
// raises a notice and hands the service to the repair pass, which scales
// it back and resolves the notice once the manager answers.
func TestClusterRunScaleBackFails(t *testing.T) {
	svc, facts, sc, in := newStopTest(t)
	sc.failUp = scaleBackAttempts
	ctx := context.Background()
	job, err := svc.CreateJob(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	run, err := svc.RunNow(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != StatusSuccessWithWarnings || !strings.Contains(run.Error, "app_web is still at 0") {
		t.Fatalf("run: %s %q", run.Status, run.Error)
	}
	if !run.Restorable() {
		t.Error("the archive of a run whose scale-back failed must stay")
	}
	key := scaledDownNoticeKey("c1", "app_web")
	if !noticeOpen(t, svc, key) {
		t.Fatal("no notice for the service left at 0")
	}
	if got := stopRows(t, svc, run.ID); !slices.Equal(got, []string{"app_web=2 pending=1 restored=false"}) {
		t.Fatalf("scale rows %v", got)
	}
	if n := svc.RepairScaledDown(ctx); n != 1 {
		t.Fatalf("repair settled %d rows", n)
	}
	if got := *facts.snap.Services[0].Replicas; got != 2 {
		t.Errorf("service at %d after the repair", got)
	}
	if noticeOpen(t, svc, key) {
		t.Error("notice still open after the repair")
	}
	if got := stopRows(t, svc, run.ID); !slices.Equal(got, []string{"app_web=2 pending=0 restored=true"}) {
		t.Errorf("scale rows after the repair %v", got)
	}
}

// A server that stopped while a run had services at 0 scales them back on
// the next start. A second start changes nothing: the run stays as the
// first start left it and nothing is scaled again.
func TestScaleRepairAfterCrash(t *testing.T) {
	tests := []struct {
		name     string
		live     uint64
		newID    string
		gone     error
		wantLive uint64
		calls    []string
	}{
		{name: "left at 0", live: 0, wantLive: 2, calls: []string{"app_web=2"}},
		{name: "crash before the scale-down", live: 2, wantLive: 2},
		{name: "scaled by a user meanwhile", live: 3, wantLive: 3},
		{name: "service recreated at 0", live: 0, newID: "s9", wantLive: 0},
		{name: "cluster removed", live: 0, gone: clusters.ErrNotFound, wantLive: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc, facts, sc, in := newStopTest(t)
			ctx := context.Background()
			job, err := svc.CreateJob(ctx, in)
			if err != nil {
				t.Fatal(err)
			}
			runID, err := svc.exec.store.startRun(ctx, job)
			if err != nil {
				t.Fatal(err)
			}
			if err := svc.exec.store.recordScaled(ctx, runID, "c1", "app", scaledService{ID: "s1", Name: "app_web"}, 2); err != nil {
				t.Fatal(err)
			}
			facts.snap.Services[0].Replicas = replicas(tt.live)
			if tt.newID != "" {
				facts.snap.Services[0].ID = tt.newID
			}
			facts.readErr = tt.gone
			if got := svc.RepairScaledDown(ctx); got != 0 || len(sc.calls) != 0 {
				t.Fatalf("repair touched a running run: %d rows, calls %v", got, sc.calls)
			}

			svc.FailInterruptedRuns(ctx)
			svc.RepairScaledDown(ctx)
			first, err := svc.GetRun(ctx, runID)
			if err != nil {
				t.Fatal(err)
			}
			if first.Status != StatusFailed {
				t.Fatalf("interrupted run %s", first.Status)
			}
			if !slices.Equal(sc.calls, tt.calls) {
				t.Errorf("scale calls %v, want %v", sc.calls, tt.calls)
			}
			if got := *facts.snap.Services[0].Replicas; got != tt.wantLive {
				t.Errorf("service at %d, want %d", got, tt.wantLive)
			}
			rows := stopRows(t, svc, runID)

			svc.FailInterruptedRuns(ctx)
			if n := svc.RepairScaledDown(ctx); n != 0 {
				t.Errorf("second start settled %d rows", n)
			}
			second, err := svc.GetRun(ctx, runID)
			if err != nil {
				t.Fatal(err)
			}
			if second.Status != first.Status || !second.FinishedAt.Equal(*first.FinishedAt) || second.Error != first.Error {
				t.Errorf("second start changed the run: %+v -> %+v", first, second)
			}
			if !slices.Equal(sc.calls, tt.calls) {
				t.Errorf("second start scaled again: %v", sc.calls)
			}
			if got := stopRows(t, svc, runID); !slices.Equal(got, rows) || !slices.Equal(rows, []string{"app_web=2 pending=0 restored=true"}) {
				t.Errorf("scale rows %v after the first start, %v after the second", rows, got)
			}
		})
	}
}

// A repair that can't reach the cluster keeps the row and raises the
// notice; it settles once the cluster answers.
func TestScaleRepairWaitsForCluster(t *testing.T) {
	svc, facts, sc, in := newStopTest(t)
	ctx := context.Background()
	job, err := svc.CreateJob(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	runID, err := svc.exec.store.startRun(ctx, job)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.exec.store.recordScaled(ctx, runID, "c1", "app", scaledService{ID: "s1", Name: "app_web"}, 2); err != nil {
		t.Fatal(err)
	}
	facts.snap.Services[0].Replicas = replicas(0)
	svc.FailInterruptedRuns(ctx)
	facts.readErr = errors.New("no manager connected")
	if n := svc.RepairScaledDown(ctx); n != 0 || len(sc.calls) != 0 {
		t.Fatalf("repair without the cluster: %d rows, calls %v", n, sc.calls)
	}
	key := scaledDownNoticeKey("c1", "app_web")
	if !noticeOpen(t, svc, key) {
		t.Fatal("no notice while the service waits at 0")
	}
	facts.readErr = nil
	if n := svc.RepairScaledDown(ctx); n != 1 || !slices.Equal(sc.calls, []string{"app_web=2"}) {
		t.Fatalf("repair with the cluster back: %d rows, calls %v", n, sc.calls)
	}
	if noticeOpen(t, svc, key) {
		t.Error("notice still open")
	}
}

// The stop option is for cluster stack jobs only.
func TestStopServicesJobRules(t *testing.T) {
	svc, _, _, in := newStopTest(t)
	ctx := context.Background()
	host := volumeJob("host-stop", in.TargetConfig.(map[string]any)["path"].(string))
	host.StopServices = true
	if _, err := svc.CreateJob(ctx, host); !errors.Is(err, ErrStopServicesKind) {
		t.Errorf("host job with stop_services: %v", err)
	}
	vol := in
	vol.Name = "volume-stop"
	vol.Sources = []Source{{Type: "volume", Name: "app_data"}}
	if _, err := svc.CreateJob(ctx, vol); !errors.Is(err, ErrStopServicesKind) {
		t.Errorf("cluster volume job with stop_services: %v", err)
	}
	if err := svc.CheckStopServices(ctx, in); err != nil {
		t.Errorf("check of a replicated service: %v", err)
	}
	svc.exec.clusterFacts().(*fakeCluster).snap.Services[0].Mode = "global"
	if err := svc.CheckStopServices(ctx, in); !errors.Is(err, ErrStopServices) {
		t.Errorf("check of a global service: %v", err)
	}
}

// A hook of a service scaled to 0 is skipped with a warning in the run
// and its manifest instead of failing the run.
func TestClusterRunSkipsHookAtZeroReplicas(t *testing.T) {
	svc, facts, root := newClusterTest(t)
	hosts := svc.exec.hosts.(clusterHosts)
	facts.snap.Services[0].Replicas = replicas(0)
	facts.snap.Tasks = []agents.SwarmTask{task("n1", false), task("n2", false)}
	ctx := context.Background()
	in := clusterVolumeJob(root)
	in.PreHooks = []Hook{{Service: "app_web", Cmd: []string{"dump"}}}
	job, err := svc.CreateJob(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	run, err := svc.RunNow(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != StatusSuccessWithWarnings || !strings.Contains(run.Error, "app_web has 0 replicas") {
		t.Fatalf("run: %s %q", run.Status, run.Error)
	}
	if len(hosts["h1"].calls)+len(hosts["h2"].calls) != 0 {
		t.Errorf("hook ran: %v %v", hosts["h1"].calls, hosts["h2"].calls)
	}
	entries := readArchive(t, filepath.Join(root, run.TargetPath))
	m, err := readClusterManifest(bytes.NewReader(entries[stackManifestName]))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(m.Warnings, func(w string) bool { return strings.Contains(w, `hook "dump" was skipped`) }) {
		t.Errorf("manifest warnings %v", m.Warnings)
	}

	facts.snap.Services[0].Replicas = replicas(1)
	if run, err = svc.RunNow(ctx, job.ID); err != nil {
		t.Fatal(err)
	}
	if run.Status != StatusFailed || !strings.Contains(run.Error, "has no running task") {
		t.Fatalf("hook of a service with replicas but no task: %s %q", run.Status, run.Error)
	}
}
