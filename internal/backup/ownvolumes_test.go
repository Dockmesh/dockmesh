package backup

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"

	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

// ownHost is a fakeHost whose server container mounts the volume "data".
type ownHost struct {
	*fakeHost
	mounts  string
	listErr error
}

func (o *ownHost) Pick(string) (hostBackupTarget, error) { return o.fakeHost, nil }

func (o *ownHost) OwnVolumes(context.Context, string) (host.OwnVolumes, error) {
	return host.FindOwnVolumes("fake", []container.Summary{{
		ID: "s", Image: host.OwnImagePrefix + "dockmesh:1", Mounts: []container.MountPoint{{Type: mount.TypeVolume, Name: o.mounts}},
	}}), o.listErr
}

func newOwnTest(t *testing.T) (*Service, *ownHost, string) {
	t.Helper()
	svc, fake, root := newExecTest(t, false)
	h := &ownHost{fakeHost: fake, mounts: "data"}
	svc.SetHostResolver(h)
	svc.SetAdminCheck(func(id string) bool { return id == "root" })
	return svc, h, root
}

// savedBefore makes job look like one an earlier version saved, with
// audit entries by users.
func savedBefore(t *testing.T, svc *Service, job *Job, users ...string) {
	t.Helper()
	raw, _ := json.Marshal(job.Sources)
	if _, err := svc.store.db.Exec(`UPDATE backup_jobs SET sources = ? WHERE id = ?`, string(raw), job.ID); err != nil {
		t.Fatal(err)
	}
	for i, u := range users {
		action := audit.ActionBackupJobUpdate
		if i == 0 {
			action = audit.ActionBackupJobCreate
		}
		addAudit(t, svc, u, action, job.Name, time.Now().Add(time.Second))
	}
}

func addAudit(t *testing.T, svc *Service, user, action, name string, at time.Time) {
	t.Helper()
	if _, err := svc.store.db.Exec(`INSERT INTO audit_log (ts, user_id, action, target) VALUES (?, ?, ?, ?)`,
		at.UTC(), user, action, "backup:"+name); err != nil {
		t.Fatal(err)
	}
}

func ownNoticeOpen(t *testing.T, svc *Service, jobID int64) bool {
	t.Helper()
	open, err := svc.notices.Open(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return hasKey(open, ownVolumeNoticeKey(jobID))
}

func ptr(b bool) *bool { return &b }

// A scheduled run reads one of Dockmesh's own volumes only for a job an
// admin saved; for jobs from before that was recorded the audit log says.
func TestScheduledRunOfOwnVolume(t *testing.T) {
	for _, tt := range []struct {
		name  string
		saved *bool
		users []string
		runs  bool
	}{
		{name: "saved by an admin", saved: ptr(true), runs: true},
		{name: "saved by someone else", saved: ptr(false)},
		{name: "earlier version, admin", users: []string{"root"}, runs: true},
		{name: "earlier version, someone else", users: []string{"bob"}},
		{name: "earlier version, admin's job changed by someone else", users: []string{"root", "bob"}},
		{name: "earlier version, no audit entries"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			svc, _, root := newOwnTest(t)
			ctx := context.Background()
			in := volumeJob("copy", root)
			in.SavedByAdmin = tt.saved
			in.PreHooks = []Hook{{Container: "c", Cmd: []string{"x"}}}
			job, err := svc.CreateJob(ctx, in)
			if err != nil {
				t.Fatal(err)
			}
			if tt.saved == nil {
				// An earlier job of that name says nothing about this one.
				addAudit(t, svc, "bob", audit.ActionBackupJobCreate, job.Name, job.CreatedAt.Add(-time.Hour))
				savedBefore(t, svc, job, tt.users...)
			}
			// Twice, as after a restart: the outcome doesn't change.
			for i := 0; i < 2; i++ {
				svc.runScheduled(job.ID, job.Name)
				runs, err := svc.ListRuns(ctx, 1)
				if err != nil || len(runs) != 1 {
					t.Fatalf("runs %v, %v", runs, err)
				}
				run := runs[0]
				if ok := run.Status == StatusSuccess; ok != tt.runs {
					t.Fatalf("status %s (%s), want success %v", run.Status, run.Error, tt.runs)
				}
				if got := ownNoticeOpen(t, svc, job.ID); got == tt.runs {
					t.Errorf("notice open %v, run allowed %v", got, tt.runs)
				}
				if tt.runs {
					if own, err := svc.RunHoldsOwnVolumes(ctx, &run); !own || err != nil {
						t.Errorf("archive holds own volumes = %v, %v", own, err)
					}
				} else if !strings.Contains(run.Error, ErrOwnVolumeJob.Error()) {
					t.Errorf("error %q", run.Error)
				}
			}
			if n := len(archives(t, root)); (n > 0) != tt.runs {
				t.Errorf("%d archives written", n)
			}
		})
	}
}

// What the audit log said once stays, also when its entries and the
// admin's account are gone.
func TestAdminJobKeepsRunning(t *testing.T) {
	svc, _, root := newOwnTest(t)
	ctx := context.Background()
	job, err := svc.CreateJob(ctx, volumeJob("copy", root))
	if err != nil {
		t.Fatal(err)
	}
	savedBefore(t, svc, job, "root")
	for i := 0; i < 2; i++ {
		run, err := svc.RunNow(ctx, job.ID)
		if err != nil || run.Status != StatusSuccess {
			t.Fatalf("run %d: %+v, %v", i, run, err)
		}
		if _, err := svc.store.db.Exec(`DELETE FROM audit_log`); err != nil {
			t.Fatal(err)
		}
		svc.SetAdminCheck(func(string) bool { return false })
	}
}

func TestSavingAsAdminAllowsTheJob(t *testing.T) {
	svc, _, root := newOwnTest(t)
	ctx := context.Background()
	in := volumeJob("copy", root)
	in.SavedByAdmin = ptr(false)
	job, err := svc.CreateJob(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if run, err := svc.RunNow(ctx, job.ID); err != nil || run.Status != StatusFailed || !ownNoticeOpen(t, svc, job.ID) {
		t.Fatalf("%+v, %v, notice %v", run, err, ownNoticeOpen(t, svc, job.ID))
	}
	in.TargetID, in.SavedByAdmin = job.TargetID, ptr(true)
	if _, err := svc.UpdateJob(ctx, job.ID, in); err != nil {
		t.Fatal(err)
	}
	if ownNoticeOpen(t, svc, job.ID) {
		t.Error("the notice stays after an admin saved the job")
	}
	if run, err := svc.RunNow(ctx, job.ID); err != nil || run.Status != StatusSuccess {
		t.Fatalf("%+v, %v", run, err)
	}
}

// Ordinary volumes don't depend on who saved the job, unless the host
// can't say which volumes are Dockmesh's own.
func TestOrdinaryVolumeRuns(t *testing.T) {
	svc, h, root := newOwnTest(t)
	h.mounts = "other"
	ctx := context.Background()
	in := volumeJob("copy", root)
	in.SavedByAdmin = ptr(false)
	job, err := svc.CreateJob(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	run, err := svc.RunNow(ctx, job.ID)
	if err != nil || run.Status != StatusSuccess {
		t.Fatalf("%+v, %v", run, err)
	}
	// Dockmesh using the volume later doesn't change what was archived.
	h.mounts = "data"
	if own, err := svc.RunHoldsOwnVolumes(ctx, run); own || err != nil {
		t.Errorf("holds own volumes = %v, %v", own, err)
	}
	h.mounts, h.listErr = "other", errors.New("timeout")
	if run, err = svc.RunNow(ctx, job.ID); err != nil || run.Status != StatusFailed || ownNoticeOpen(t, svc, job.ID) {
		t.Errorf("host can't be listed: %+v, %v", run, err)
	}
}

// A stack that mounts one of Dockmesh's own volumes is refused, too, and
// archives from before the marker are judged by their volume list.
func TestStackWithOwnVolume(t *testing.T) {
	svc, h, root := newOwnTest(t)
	mgr, err := stacks.NewManager(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	svc.stacks, svc.exec.stacks = mgr, mgr
	if _, err := mgr.Create("web", "services:\n  a:\n    image: nginx\n    volumes: [data:/d]\nvolumes:\n  data:\n    name: data\n    external: true\n", ""); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	in := volumeJob("copy", root)
	in.Sources = []Source{{Type: "stack", Name: "web"}}
	in.SavedByAdmin = ptr(false)
	job, err := svc.CreateJob(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if run, err := svc.RunNow(ctx, job.ID); err != nil || run.Status != StatusFailed || len(archives(t, root)) != 0 {
		t.Fatalf("%+v, %v, archives %v", run, err, archives(t, root))
	}
	h.mounts = "other"
	run, err := svc.RunNow(ctx, job.ID)
	if err != nil || run.Status != StatusSuccess {
		t.Fatalf("%+v, %v", run, err)
	}
	h.mounts = "data"
	run.ownVolumes = nil
	if own, err := svc.RunHoldsOwnVolumes(ctx, run); !own || err != nil {
		t.Errorf("archive without a marker: holds own volumes = %v, %v", own, err)
	}
}
