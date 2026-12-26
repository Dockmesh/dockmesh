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

// ownHost is a fakeHost whose server container mounts the volume mounts.
type ownHost struct {
	*fakeHost
	mounts  string
	extra   []container.Summary
	listErr error
	onList  func()
}

func (o *ownHost) Pick(string) (hostBackupTarget, error) { return o.fakeHost, nil }

func (o *ownHost) OwnVolumes(context.Context, string) (host.OwnVolumes, error) {
	if o.onList != nil {
		o.onList()
	}
	if o.listErr != nil {
		return host.OwnVolumes{}, o.listErr
	}
	return host.FindOwnVolumes("fake", append([]container.Summary{{
		ID: "s", Image: host.OwnImagePrefix + "dockmesh:1", Mounts: []container.MountPoint{{Type: mount.TypeVolume, Name: o.mounts}},
	}}, o.extra...)), nil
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
			// The second run relies on what the first one recorded.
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

// A run whose target someone else changes while it starts must not write
// there on the approval it read before.
func TestApprovalRevokedWhileTheRunStarts(t *testing.T) {
	svc, h, root := newOwnTest(t)
	ctx := context.Background()
	in := volumeJob("copy", root)
	in.SavedByAdmin = ptr(true)
	job, err := svc.CreateJob(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	h.onList = func() {
		if err := svc.RevokeJobApproval(ctx, job.ID); err != nil {
			t.Error(err)
		}
	}
	run, err := svc.RunNow(ctx, job.ID)
	if err != nil || run.Status != StatusFailed || !strings.Contains(run.Error, ErrOwnVolumeJob.Error()) {
		t.Fatalf("%+v, %v", run, err)
	}
	if n := len(archives(t, root)); n != 0 {
		t.Errorf("%d archives written", n)
	}
	if !ownNoticeOpen(t, svc, job.ID) {
		t.Error("no notice")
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

// Earlier changes to the target or through an API token don't count as an
// admin's.
func TestJobAuthorsBeforeTheRecord(t *testing.T) {
	for name, stmt := range map[string]string{
		"token":  `INSERT INTO audit_log (ts, user_id, action, target, details) VALUES (?, 'root', 'backup.job_update', 'backup:copy', '{"api_token_id":3}')`,
		"target": `INSERT INTO audit_log (ts, user_id, action, target) VALUES (?, 'bob', 'backup.target_update', 'backup-target:1')`,
	} {
		t.Run(name, func(t *testing.T) {
			svc, _, root := newOwnTest(t)
			job, err := svc.CreateJob(t.Context(), volumeJob("copy", root))
			if err != nil {
				t.Fatal(err)
			}
			savedBefore(t, svc, job, "root")
			if ok, err := svc.exec.savedByAdmin(t.Context(), &Job{Name: job.Name, CreatedAt: job.CreatedAt, TargetID: job.TargetID}); !ok || err != nil {
				t.Fatalf("admin's job: %v (%v)", ok, err)
			}
			if _, err := svc.store.db.Exec(stmt, time.Now().Add(time.Second).UTC()); err != nil {
				t.Fatal(err)
			}
			if ok, err := svc.exec.savedByAdmin(t.Context(), &Job{Name: job.Name, CreatedAt: job.CreatedAt, TargetID: job.TargetID}); ok || err != nil {
				t.Errorf("counts as an admin's: %v (%v)", ok, err)
			}
		})
	}
}

// An admin approves the own volumes the stack had at the save, not those
// someone adds to its compose file later.
func TestApprovalEndsWithTheStacksVolumes(t *testing.T) {
	const with, without = "services:\n  a:\n    image: nginx\nvolumes:\n  x:\n    name: data\n    external: true\n", "services:\n  a:\n    image: nginx\n"
	for _, tt := range []struct {
		name, atSave, later string
		listErr             error
		runs                bool
	}{
		{"had it", with, with, nil, true},
		{"added later", without, with, nil, false},
		{"not known at the save", with, with, errors.New("timeout"), true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			svc, h, root := newOwnTest(t)
			mgr, err := stacks.NewManager(t.TempDir(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer mgr.Close()
			svc.stacks, svc.exec.stacks = mgr, mgr
			if _, err := mgr.Create("web", tt.atSave, ""); err != nil {
				t.Fatal(err)
			}
			in := volumeJob("copy", root)
			in.Sources, in.SavedByAdmin = []Source{{Type: "stack", Name: "web"}}, ptr(true)
			h.listErr = tt.listErr
			job, err := svc.CreateJob(t.Context(), in)
			if err != nil {
				t.Fatal(err)
			}
			h.listErr = nil
			if _, err := mgr.Update("web", tt.later, ""); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				run, err := svc.RunNow(t.Context(), job.ID)
				if err != nil || (run.Status == StatusSuccess) != tt.runs {
					t.Fatalf("%+v, %v, want success %v", run, err, tt.runs)
				}
			}
			if ownNoticeOpen(t, svc, job.ID) == tt.runs {
				t.Error("the notice doesn't fit the outcome")
			}
			if job, _ = svc.GetJob(t.Context(), job.ID); job.approvedOwn == nil {
				t.Error("the approved volumes are not recorded")
			}
		})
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

// A hook runs in a container that mounts an own volume only for a job an
// admin saved, also when the job reads another volume.
func TestHookInContainerWithOwnVolume(t *testing.T) {
	for _, tt := range []struct {
		name      string
		admin     bool
		container string
		listErr   error
		runs      bool
	}{
		{name: "saved by an admin", admin: true, container: "reader", runs: true},
		{name: "saved by someone else", container: "reader"},
		{name: "ordinary container", container: "plain", runs: true},
		{name: "a spelling only Docker resolves", container: "./reader"},
		{name: "host not listed, admin", admin: true, container: "reader", listErr: errors.New("timeout"), runs: true},
		{name: "host not listed", container: "plain", listErr: errors.New("timeout")},
	} {
		for _, phase := range []string{"pre", "post"} {
			t.Run(tt.name+" "+phase, func(t *testing.T) {
				svc, h, root := newOwnTest(t)
				h.mounts = "state"
				h.extra = []container.Summary{
					{ID: "r1", Names: []string{"/reader"}, Image: "alpine", Mounts: []container.MountPoint{{Type: mount.TypeVolume, Name: "state"}}},
					{ID: "p1", Names: []string{"/plain"}, Image: "alpine"},
				}
				in := volumeJob("copy", root)
				in.SavedByAdmin = &tt.admin
				hooks := []Hook{{Container: tt.container, Cmd: []string{"cat"}}}
				if phase == "pre" {
					in.PreHooks = hooks
				} else {
					in.PostHooks = hooks
				}
				job, err := svc.CreateJob(context.Background(), in)
				if err != nil {
					t.Fatal(err)
				}
				guard := svc.exec.newOwnVolumeGuard(job, 1)
				h.listErr = tt.listErr
				ran, err := svc.exec.runHooks(context.Background(), 1, phase, h.fakeHost, hooks, guard)
				if (ran == 1) != tt.runs || (err == nil) != tt.runs {
					t.Errorf("ran %d, err %v, want run %v", ran, err, tt.runs)
				}
				if got := len(h.calls) > 0; got != tt.runs {
					t.Errorf("container called %v", h.calls)
				}
				if !tt.runs && tt.listErr == nil && tt.container == "reader" && (!errors.Is(err, ErrOwnVolumeHook) || !ownNoticeOpen(t, svc, job.ID)) {
					t.Errorf("err %v, want the hook refused with a notice", err)
				}
			})
		}
	}
}
