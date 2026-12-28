package backup

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/dockmesh/dockmesh/internal/backup/targets"
	"github.com/dockmesh/dockmesh/internal/notifications"
	"github.com/dockmesh/dockmesh/internal/rbac"
)

// blockingHost holds the volume stream open until release is closed.
type blockingHost struct {
	*fakeHost
	release chan struct{}
}

func (b *blockingHost) Pick(string) (hostBackupTarget, error) { return b, nil }

func (b *blockingHost) VolumeTar(ctx context.Context, name string) (io.ReadCloser, error) {
	select {
	case <-b.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return b.fakeHost.VolumeTar(ctx, name)
}

func waitRun(t *testing.T, svc *Service, id int64) *Run {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		r, err := svc.GetRun(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if r.Status != StatusRunning {
			return r
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("run %d still running", id)
	return nil
}

func TestStartRunAsyncAndSkipIfRunning(t *testing.T) {
	svc, fake, root := newExecTest(t, false)
	blocking := &blockingHost{fakeHost: fake, release: make(chan struct{})}
	svc.SetHostResolver(blocking)
	ctx, cancel := context.WithCancel(context.Background())

	job, err := svc.CreateJob(ctx, volumeJob("async", root))
	if err != nil {
		t.Fatal(err)
	}
	run, err := svc.StartRun(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != StatusRunning {
		t.Fatalf("StartRun should return the running run, got %s", run.Status)
	}
	// The caller going away must not cancel the run.
	cancel()

	if _, err := svc.StartRun(context.Background(), job.ID); !errors.Is(err, ErrJobRunning) {
		t.Fatalf("second start while running: %v", err)
	}
	svc.runScheduled(job.ID, job.Name)
	runs, _ := svc.ListRuns(context.Background(), 10)
	if len(runs) != 1 {
		t.Fatalf("scheduled fire during a run should be skipped, got %d runs", len(runs))
	}

	close(blocking.release)
	if got := waitRun(t, svc, run.ID); got.Status != StatusSuccess {
		t.Fatalf("async run: %+v", got)
	}
	// The run's status is written before its goroutine frees the job.
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, err := svc.RunNow(context.Background(), job.ID)
		if err == nil {
			break
		}
		if !errors.Is(err, ErrJobRunning) || time.Now().After(deadline) {
			t.Fatalf("job should be free again: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestStartFailsInterruptedRuns(t *testing.T) {
	svc, _, root := newExecTest(t, false)
	ctx := context.Background()
	job, err := svc.CreateJob(ctx, volumeJob("crash", root))
	if err != nil {
		t.Fatal(err)
	}
	id, err := svc.exec.begin(ctx, job)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.store.setRunPath(ctx, id, "jobs/x/partial.tar.gz", nil); err != nil {
		t.Fatal(err)
	}
	svc.FailInterruptedRuns(ctx)
	r, _ := svc.GetRun(ctx, id)
	if r.Status != StatusFailed || r.FinishedAt == nil {
		t.Fatalf("interrupted run: %+v", r)
	}
	partial, _ := svc.store.partialRuns(ctx, job.ID)
	if len(partial) != 1 {
		t.Fatalf("interrupted run's file should be queued for cleanup: %+v", partial)
	}
}

func TestTimezone(t *testing.T) {
	svc, _, root := newExecTest(t, false)
	ctx := context.Background()
	if err := svc.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer svc.Stop()
	in := volumeJob("tz", root)
	in.Schedule = "0 3 * * *"
	job, err := svc.CreateJob(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.SetTimezone(ctx, "Mars/Olympus"); err == nil {
		t.Fatal("unknown zone accepted")
	}
	for _, zone := range []string{"Asia/Tokyo", "America/New_York"} {
		if err := svc.SetTimezone(ctx, zone); err != nil {
			t.Fatal(err)
		}
		got, _ := svc.GetJob(ctx, job.ID)
		if got.NextRunAt == nil {
			t.Fatal("no next run after changing the zone")
		}
		loc, _ := time.LoadLocation(zone)
		if h := got.NextRunAt.In(loc).Hour(); h != 3 {
			t.Fatalf("%s: next run at %v, want 03:00 local", zone, got.NextRunAt.In(loc))
		}
		if info := svc.ScheduleInfo(); info.Timezone != zone || info.Source != "setting" {
			t.Fatalf("schedule info: %+v", info)
		}
	}
	if err := svc.SetTimezone(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if info := svc.ScheduleInfo(); info.Source != "server" {
		t.Fatalf("empty setting should fall back to the server zone: %+v", info)
	}
}

func TestScheduleSince(t *testing.T) {
	svc, _, root := newExecTest(t, false)
	ctx := context.Background()
	in := volumeJob("since", root)
	in.Schedule = "0 3 * * *"
	job, err := svc.CreateJob(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	update := func(change func(*JobInput)) func() error {
		return func() error {
			change(&in)
			_, err := svc.UpdateJob(ctx, job.ID, in)
			return err
		}
	}
	enable := func(on bool) func() error {
		return func() error {
			in.Enabled = on
			_, err := svc.SetJobEnabled(ctx, job.ID, on)
			return err
		}
	}
	steps := []struct {
		name string
		do   func() error
		want bool
	}{
		{"saved unchanged", update(func(*JobInput) {}), false},
		{"other field", update(func(in *JobInput) { in.RetentionCount = 9 }), false},
		{"schedule", update(func(in *JobInput) { in.Schedule = "0 4 * * *" }), true},
		{"paused", enable(false), false},
		{"resumed", enable(true), true},
		{"enabled again while enabled", enable(true), false},
		{"paused by saving", update(func(in *JobInput) { in.Enabled = false; in.RetentionCount = 8 }), false},
		{"resumed by saving", update(func(in *JobInput) { in.Enabled = true }), true},
		{"time zone", func() error { return svc.ChangeTimezone(ctx, "Asia/Tokyo") }, true},
		{"same time zone", func() error { return svc.ChangeTimezone(ctx, "Asia/Tokyo") }, false},
		{"time zone at start", func() error { return svc.SetTimezone(ctx, "Asia/Tokyo") }, false},
		{"unknown time zone", func() error {
			if svc.ChangeTimezone(ctx, "Mars/Olympus") == nil {
				t.Error("unknown zone accepted")
			}
			return nil
		}, false},
	}
	for _, step := range steps {
		if _, err := svc.store.db.Exec(`UPDATE backup_jobs SET schedule_since = NULL`); err != nil {
			t.Fatal(err)
		}
		if err := step.do(); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		var since sql.NullTime
		if err := svc.store.db.QueryRow(`SELECT schedule_since FROM backup_jobs WHERE id = ?`, job.ID).Scan(&since); err != nil {
			t.Fatal(err)
		}
		if since.Valid != step.want {
			t.Errorf("%s: schedule_since set = %v, want %v", step.name, since.Valid, step.want)
		}
	}
	if got := svc.Location().String(); got != "Asia/Tokyo" {
		t.Errorf("Location = %s", got)
	}
}

func TestScheduledJobRunsOnceAcrossFallBack(t *testing.T) {
	svc, _, root := newExecTest(t, false)
	ctx := context.Background()
	if err := svc.SetTimezone(ctx, "Europe/Vienna"); err != nil {
		t.Fatal(err)
	}
	in := volumeJob("dst", root)
	in.Schedule = "30 2 * * *"
	job, err := svc.CreateJob(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	svc.mu.Lock()
	entry := svc.cron.Entry(svc.entryIDs[job.ID])
	svc.mu.Unlock()
	if entry.Schedule == nil {
		t.Fatal("job not scheduled")
	}
	loc, _ := time.LoadLocation("Europe/Vienna")

	// Walk the scheduler's own entry the way its run loop does.
	var fired []string
	end := time.Date(2027, 11, 1, 12, 0, 0, 0, time.UTC)
	for at := entry.Schedule.Next(time.Date(2027, 10, 30, 12, 0, 0, 0, time.UTC).In(loc)); at.Before(end); at = entry.Schedule.Next(at) {
		fired = append(fired, at.UTC().Format(time.RFC3339))
	}
	want := []string{"2027-10-31T00:30:00Z", "2027-11-01T01:30:00Z"}
	if strings.Join(fired, " ") != strings.Join(want, " ") {
		t.Fatalf("fired at %v, want %v", fired, want)
	}

	ran := time.Date(2027, 10, 31, 2, 30, 0, 0, time.FixedZone("CEST", 2*3600)).In(loc)
	next := entry.Schedule.Next(ran)
	if want := "2027-11-01T02:30:00+01:00"; next.Format(time.RFC3339) != want {
		t.Fatalf("next run after the 02:30 CEST run = %s, want %s", next.Format(time.RFC3339), want)
	}
}

func TestInlineTargetsMigrate(t *testing.T) {
	svc, _, root := newExecTest(t, false)
	ctx := context.Background()
	db := svc.store.db
	// Two legacy jobs with the same inline config and one with another.
	for _, j := range []struct{ name, cfg string }{
		{"a", `{"path":"` + jsonEscape(root) + `"}`},
		{"b", `{"path":"` + jsonEscape(root) + `"}`},
		{"c", `{"host":"nas","username":"u","host_key":"ssh-ed25519 AAAA"}`},
	} {
		typ := "local"
		if j.name == "c" {
			typ = "sftp"
		}
		if _, err := db.Exec(`INSERT INTO backup_jobs (name, host_id, encrypt, target_type, target_config, sources) VALUES (?, 'fake', 0, ?, ?, '[{"type":"volume","name":"data"}]')`,
			j.name, typ, j.cfg); err != nil {
			t.Fatal(err)
		}
	}
	n, err := svc.MigrateInlineTargets(ctx)
	if err != nil || n != 3 {
		t.Fatalf("migrated %d: %v", n, err)
	}
	if n, _ := svc.MigrateInlineTargets(ctx); n != 0 {
		t.Fatalf("second pass migrated %d jobs", n)
	}
	jobs, _ := svc.ListJobs(ctx)
	ids := map[string]int64{}
	for _, j := range jobs {
		if j.TargetID == 0 {
			t.Fatalf("job %s has no target", j.Name)
		}
		ids[j.Name] = j.TargetID
	}
	if ids["a"] != ids["b"] || ids["a"] == ids["c"] {
		t.Fatalf("identical configs should share a target: %v", ids)
	}
	st := targets.NewTargetStore(db, nil)
	sftp, err := st.Get(ctx, ids["c"])
	if err != nil {
		t.Fatal(err)
	}
	if cfg, _ := sftp.Config.(map[string]any); cfg["host_key"] != "ssh-ed25519 AAAA" {
		t.Fatalf("recorded host key lost: %v", sftp.Config)
	}
	if err := st.Delete(ctx, ids["a"]); !errors.Is(err, targets.ErrTargetInUse) {
		t.Fatalf("deleting a used target: %v", err)
	}

	// The migrated jobs still run.
	var a Job
	for _, j := range jobs {
		if j.Name == "a" {
			a = j
		}
	}
	if r, err := svc.RunNow(ctx, a.ID); err != nil || r.Status != StatusSuccess {
		t.Fatalf("run after migration: %v %+v", err, r)
	}
}

func TestInlineTargetMigrationFieldsAndNames(t *testing.T) {
	svc, _, _ := newExecTest(t, false)
	ctx := context.Background()
	db := svc.store.db
	s3 := `{"endpoint":"s3.lan:3900","region":"garage","bucket":"bk","prefix":"p","access_key":"AK","secret_key":"SK","use_ssl":true,"ca_cert":"-----BEGIN CERTIFICATE-----\nX\n-----END CERTIFICATE-----"}`
	sftpKey := `{"host":"nas.lan","port":22,"username":"u","private_key":"-----BEGIN OPENSSH PRIVATE KEY-----\nK\n-----END OPENSSH PRIVATE KEY-----","path":"/bk"}`
	smb := `{"host":"nas.lan","share":"bk","username":"u","password":"pw","domain":"CORP","path":"x"}`
	dav := `{"url":"https://dav.lan:8443/remote.php","username":"u","password":"pw","path":"/"}`
	for _, j := range []struct{ name, typ, cfg string }{
		{"s3", "s3", s3},
		{"sftp-no-key", "sftp", sftpKey},
		{"sftp-key", "sftp", sftpKey[:len(sftpKey)-1] + `,"host_key":"ssh-ed25519 AAAA"}`},
		{"sftp-other-key", "sftp", sftpKey[:len(sftpKey)-1] + `,"host_key":"ssh-ed25519 BBBB"}`},
		{"smb", "smb", smb},
		{"dav", "webdav", dav},
	} {
		if _, err := db.Exec(`INSERT INTO backup_jobs (name, host_id, encrypt, target_type, target_config, sources) VALUES (?, 'fake', 0, ?, ?, '[{"type":"volume","name":"data"}]')`,
			j.name, j.typ, j.cfg); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := svc.MigrateInlineTargets(ctx); err != nil || n != 6 {
		t.Fatalf("migrated %d: %v", n, err)
	}
	jobs, _ := svc.ListJobs(ctx)
	ids := map[string]int64{}
	for _, j := range jobs {
		ids[j.Name] = j.TargetID
	}
	if ids["sftp-no-key"] != ids["sftp-key"] || ids["sftp-key"] == ids["sftp-other-key"] {
		t.Fatalf("sftp jobs: same settings share a target unless their accepted host keys differ: %v", ids)
	}

	st := targets.NewTargetStore(db, nil)
	cfgOf := func(name string) (string, map[string]any) {
		tg, err := st.Get(ctx, ids[name])
		if err != nil {
			t.Fatal(err)
		}
		m, _ := tg.Config.(map[string]any)
		return tg.Name, m
	}
	tests := []struct {
		job, wantName string
		want          map[string]any
	}{
		{"s3", "s3-s3.lan:3900/bk (migrated)", map[string]any{"secret_key": "SK", "use_ssl": true, "ca_cert": "-----BEGIN CERTIFICATE-----\nX\n-----END CERTIFICATE-----"}},
		{"sftp-key", "sftp-nas.lan (migrated)", map[string]any{"private_key": "-----BEGIN OPENSSH PRIVATE KEY-----\nK\n-----END OPENSSH PRIVATE KEY-----", "host_key": "ssh-ed25519 AAAA"}},
		{"sftp-other-key", "sftp-nas.lan (migrated) (2)", map[string]any{"host_key": "ssh-ed25519 BBBB"}},
		{"smb", "smb-nas.lan (migrated)", map[string]any{"password": "pw", "domain": "CORP"}},
		{"dav", "webdav-dav.lan:8443 (migrated)", map[string]any{"password": "pw"}},
	}
	for _, tc := range tests {
		t.Run(tc.job, func(t *testing.T) {
			name, cfg := cfgOf(tc.job)
			if name != tc.wantName {
				t.Errorf("target name %q, want %q", name, tc.wantName)
			}
			for k, v := range tc.want {
				if cfg[k] != v {
					t.Errorf("%s = %v, want %v", k, cfg[k], v)
				}
			}
		})
	}
}

func TestJobWithSavedTarget(t *testing.T) {
	svc, _, root := newExecTest(t, false)
	ctx := context.Background()
	st := svc.store.targets()
	tgt, err := st.Create(ctx, targets.TargetInput{Name: "disk", Type: "local", Config: map[string]any{"path": root}})
	if err != nil {
		t.Fatal(err)
	}
	in := volumeJob("saved", root)
	in.TargetID, in.TargetType, in.TargetConfig = tgt.ID, "", nil
	job, err := svc.CreateJob(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if job.TargetID != tgt.ID || job.TargetType != "local" {
		t.Fatalf("job target: %+v", job)
	}
	in.Name, in.TargetID = "saved-elsewhere", 9999
	if _, err := svc.CreateJob(ctx, in); !errors.Is(err, ErrTargetNotFound) {
		t.Fatalf("unknown target: %v", err)
	}
	// An inline target becomes a saved one named after the job.
	inline, err := svc.CreateJob(ctx, volumeJob("inline", root))
	if err != nil {
		t.Fatal(err)
	}
	saved, err := st.Get(ctx, inline.TargetID)
	if err != nil || saved.Name != "inline" {
		t.Fatalf("inline target not saved: %v %+v", err, saved)
	}
}

func jsonEscape(s string) string {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' || s[i] == '"' {
			out = append(out, '\\')
		}
		out = append(out, s[i])
	}
	return string(out)
}

func TestInlineTargetMigrationKeepsSystemJobApart(t *testing.T) {
	svc, _, _ := newExecTest(t, false)
	ctx := context.Background()
	cfg := `{"host":"nas.lan","username":"u","password":"pw","path":"/bk"}`
	for _, j := range []struct{ name, sources string }{
		{"web", `[{"type":"volume","name":"data"}]`},
		{"sys", `[{"type":"system","name":"dockmesh"}]`},
	} {
		if _, err := svc.store.db.Exec(`INSERT INTO backup_jobs (name, encrypt, target_type, target_config, sources) VALUES (?, 0, 'sftp', ?, ?)`, j.name, cfg, j.sources); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := svc.MigrateInlineTargets(ctx); err != nil || n != 2 {
		t.Fatalf("migrated %d: %v", n, err)
	}
	jobs, _ := svc.ListJobs(ctx)
	ids := map[string]int64{}
	for _, j := range jobs {
		ids[j.Name] = j.TargetID
	}
	if ids["web"] == 0 || ids["web"] == ids["sys"] {
		t.Fatalf("system job shares a target with another job: %v", ids)
	}
}

type recordingAccess struct{ got []notifications.EmitInput }

func (r *recordingAccess) CanReceive(_ context.Context, _ string, in notifications.EmitInput) bool {
	r.got = append(r.got, in)
	return true
}

type oneUser struct{}

func (oneUser) ListActiveUserIDs(context.Context) ([]string, error) { return []string{"u1"}, nil }

// A scheduled fire skipped because the job still runs reaches the job's
// backup viewers, scoped to its host.
func TestSkippedRunNotifiesJobAudience(t *testing.T) {
	svc, _, root := newExecTest(t, false)
	ctx := context.Background()
	if _, err := svc.store.db.Exec(`INSERT INTO users (id, username, password) VALUES ('u1', 'u1', 'x')`); err != nil {
		t.Fatal(err)
	}
	access := &recordingAccess{}
	n := notifications.NewService(svc.store.db)
	n.SetUserDirectory(oneUser{})
	n.SetAccessChecker(access)
	svc.SetNotifier(n)
	job, err := svc.CreateJob(ctx, volumeJob("busy", root))
	if err != nil {
		t.Fatal(err)
	}
	if !svc.claim(job.ID) {
		t.Fatal("claim")
	}
	defer svc.release(job.ID)

	svc.runScheduled(job.ID, job.Name)

	if len(access.got) != 1 {
		t.Fatalf("emitted %d notifications, want 1", len(access.got))
	}
	in := access.got[0]
	if in.Perm != rbac.PermBackupsView || in.HostID != "fake" || in.Unscoped || in.Kind != notifications.KindBackupFail {
		t.Errorf("addressed as perm %q host %q unscoped %v kind %q", in.Perm, in.HostID, in.Unscoped, in.Kind)
	}
	list, err := n.List(ctx, "u1", false, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Title != "Backup skipped: busy" {
		t.Errorf("bell = %+v", list)
	}
}
