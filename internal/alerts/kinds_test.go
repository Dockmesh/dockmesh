package alerts

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dockmesh/dockmesh/internal/db/dbtest"
	"github.com/dockmesh/dockmesh/internal/i18n"
	"github.com/dockmesh/dockmesh/internal/system"
)

func eventRule(t *testing.T, s *Service, in RuleInput) *Rule {
	t.Helper()
	if in.Name == "" {
		in.Name = in.Kind
	}
	in.Enabled = true
	r, err := s.Create(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	rules, err := s.ListRules(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	s.setRules(rules)
	return r
}

func statuses(t *testing.T, database *sql.DB, ruleID int64) []string {
	t.Helper()
	var out []string
	for _, h := range historyOf(t, database, ruleID) {
		out = append(out, h.status)
	}
	return out
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func ev(action string, at time.Duration, attrs ...string) ContainerEvent {
	e := ContainerEvent{HostID: "local", Container: "web", Stack: "shop", Action: action, Time: evalNow.Add(at)}
	if len(attrs) > 0 {
		e.ExitCode = attrs[0]
	}
	return e
}

func TestContainerEventRules(t *testing.T) {
	tests := []struct {
		name   string
		rule   RuleInput
		events []ContainerEvent
		want   []string
	}{
		{
			name: "restart loop fires at the third crash in the window",
			rule: RuleInput{Kind: KindRestartLoop, Threshold: 3, DurationSeconds: 600},
			events: []ContainerEvent{
				ev("die", 0, "1"), ev("start", time.Second),
				ev("die", time.Minute, "1"), ev("start", time.Minute+time.Second),
				ev("die", 2*time.Minute, "1"), ev("die", 3*time.Minute, "1"),
			},
			want: []string{"fired"},
		},
		{
			name: "restarts spread beyond the window don't fire",
			rule: RuleInput{Kind: KindRestartLoop, Threshold: 3, DurationSeconds: 600},
			events: []ContainerEvent{
				ev("die", 0, "1"), ev("die", 8*time.Minute, "1"), ev("die", 16*time.Minute, "1"),
			},
		},
		{
			name: "docker stop and restart are not crashes",
			rule: RuleInput{Kind: KindRestartLoop, Threshold: 2, DurationSeconds: 600},
			events: []ContainerEvent{
				ev("kill", 0), ev("die", time.Second, "137"), ev("stop", 2*time.Second),
				ev("kill", 10*time.Second), ev("die", 11*time.Second, "143"),
			},
		},
		{
			name:   "unexpected stop fires and resolves on start",
			rule:   RuleInput{Kind: KindContainerStopped},
			events: []ContainerEvent{ev("die", 0, "1"), ev("start", time.Minute)},
			want:   []string{"fired", "resolved"},
		},
		{
			name:   "clean exit is not unexpected",
			rule:   RuleInput{Kind: KindContainerStopped},
			events: []ContainerEvent{ev("die", 0, "0")},
		},
		{
			name: "unhealthy fires once and resolves",
			rule: RuleInput{Kind: KindUnhealthy},
			events: []ContainerEvent{
				ev("health_status: unhealthy", 0), ev("health_status: unhealthy", time.Minute),
				ev("health_status: healthy", 2*time.Minute),
			},
			want: []string{"fired", "resolved"},
		},
		{
			name:   "oom is one-shot",
			rule:   RuleInput{Kind: KindOOM},
			events: []ContainerEvent{ev("oom", 0), ev("die", time.Second, "137")},
			want:   []string{"fired"},
		},
		{
			name:   "stack scope excludes other stacks",
			rule:   RuleInput{Kind: KindOOM, ScopeStack: "other"},
			events: []ContainerEvent{ev("oom", 0)},
		},
		{
			name:   "host scope excludes other hosts",
			rule:   RuleInput{Kind: KindOOM, ScopeHost: "agent-1"},
			events: []ContainerEvent{ev("oom", 0)},
		},
		{
			name:   "container filter matches by name",
			rule:   RuleInput{Kind: KindOOM, ContainerFilter: "db"},
			events: []ContainerEvent{ev("oom", 0)},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, database := newEvalService(t)
			r := eventRule(t, s, tt.rule)
			for _, e := range tt.events {
				s.handleEvent(context.Background(), e)
			}
			if got := statuses(t, database, r.ID); !equalStrings(got, tt.want) {
				t.Fatalf("history = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestRestartLoopResolvesWhenQuiet(t *testing.T) {
	s, database := newEvalService(t)
	r := eventRule(t, s, RuleInput{Kind: KindRestartLoop, Threshold: 2, DurationSeconds: 300})
	s.handleEvent(context.Background(), ev("die", 0, "1"))
	s.handleEvent(context.Background(), ev("die", time.Minute, "1"))

	s.expireRestartLoops(context.Background(), r, evalNow.Add(3*time.Minute))
	s.expireRestartLoops(context.Background(), r, evalNow.Add(7*time.Minute))
	if got := statuses(t, database, r.ID); !equalStrings(got, []string{"fired", "resolved"}) {
		t.Fatalf("history = %v", got)
	}
}

func TestScopeByHostTag(t *testing.T) {
	s, database := newEvalService(t)
	s.SetSources(Sources{HostTags: func(id string) []string {
		if id == "agent-1" {
			return []string{"prod"}
		}
		return nil
	}})
	r := eventRule(t, s, RuleInput{Kind: KindOOM, ScopeTag: "prod"})
	s.handleEvent(context.Background(), ContainerEvent{HostID: "local", Container: "web", Action: "oom", Time: evalNow})
	s.handleEvent(context.Background(), ContainerEvent{HostID: "agent-1", HostName: "edge", Container: "web", Action: "oom", Time: evalNow})

	rows, err := database.Query(`SELECT container_name FROM alert_history WHERE rule_id = ?`, r.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var n string
		_ = rows.Scan(&n)
		got = append(got, n)
	}
	if !equalStrings(got, []string{"edge/web"}) {
		t.Fatalf("targets = %v, want [edge/web]", got)
	}
}

func TestHostOffline(t *testing.T) {
	s, database := newEvalService(t)
	r := eventRule(t, s, RuleInput{Kind: KindHostOffline, DurationSeconds: 300})
	seen := evalNow.Add(-10 * time.Minute)
	if _, err := database.Exec(`INSERT INTO agents (id, name, status, last_seen_at) VALUES ('a1', 'edge', 'offline', ?), ('a2', 'blip', 'offline', ?)`,
		seen, evalNow.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := s.evalHostOffline(ctx, r, evalNow); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`UPDATE agents SET status = 'online' WHERE id = 'a1'`); err != nil {
		t.Fatal(err)
	}
	if err := s.evalHostOffline(ctx, r, evalNow.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got := statuses(t, database, r.ID); !equalStrings(got, []string{"fired", "resolved"}) {
		t.Fatalf("history = %v", got)
	}
}

func TestDiskUsage(t *testing.T) {
	s, database := newEvalService(t)
	r := eventRule(t, s, RuleInput{Kind: KindDiskUsage, Threshold: 90})
	snapshot := func(containerdPct, homePct float64) []HostMounts {
		return []HostMounts{{HostID: "local", HostName: "local", Mounts: []system.Mount{
			{MountPoint: "/var/lib/containerd", Total: 100, Percent: containerdPct, Roles: []string{system.RoleContainerdRoot}},
			{MountPoint: "/home", Total: 100, Percent: homePct},
		}}}
	}
	ctx := context.Background()
	s.evalDisk(ctx, r, snapshot(95, 99), evalNow)
	s.evalDisk(ctx, r, snapshot(89, 99), evalNow.Add(time.Minute))
	s.evalDisk(ctx, r, snapshot(80, 99), evalNow.Add(2*time.Minute))
	if got := statuses(t, database, r.ID); !equalStrings(got, []string{"fired", "resolved"}) {
		t.Fatalf("history = %v, want fire on the containerd mount only and resolve below the hysteresis", got)
	}
}

func TestDiskUsageResolvesGoneMounts(t *testing.T) {
	stacks := system.Mount{MountPoint: "/var/lib/dockmesh/stacks", Total: 100, Percent: 95, Roles: []string{system.RoleStacks}}
	root := system.Mount{MountPoint: "/", Total: 100, Percent: 20, Roles: []string{system.RoleDockerRoot}}
	stalled := stacks
	stalled.Total, stalled.Percent = 0, 0
	tests := []struct {
		name string
		host string
		next []system.Mount
		want []string
	}{
		{"local mount unmounted", "local", []system.Mount{root}, []string{"fired", "resolved"}},
		{"agent mount unmounted", "a1", []system.Mount{root}, []string{"fired", "resolved"}},
		{"statfs timed out keeps the alert", "a1", []system.Mount{root, stalled}, []string{"fired"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, database := newEvalService(t)
			r := eventRule(t, s, RuleInput{Kind: KindDiskUsage, Threshold: 90})
			ctx := context.Background()
			s.evalDisk(ctx, r, []HostMounts{{HostID: tt.host, HostName: "edge", Mounts: []system.Mount{root, stacks}}}, evalNow)
			s.evalDisk(ctx, r, []HostMounts{
				{HostID: tt.host, HostName: "edge", Mounts: tt.next},
				{HostID: "a2", HostName: "edge2", Mounts: []system.Mount{root}},
			}, evalNow.Add(time.Minute))
			if got := statuses(t, database, r.ID); !equalStrings(got, tt.want) {
				t.Fatalf("history = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestBackupFailedOnlyAnnouncesNewRuns(t *testing.T) {
	s, database := newEvalService(t)
	r := eventRule(t, s, RuleInput{Kind: KindBackupFailed})
	insert := func(status string) {
		if _, err := database.Exec(`INSERT INTO backup_runs (job_id, job_name, status, error) VALUES (1, 'nightly', ?, 'disk full')`, status); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	insert("failed")
	runs, err := s.newFailedRuns(ctx)
	if err != nil || len(runs) != 0 {
		t.Fatalf("first read must only set the high-water mark: %v %v", runs, err)
	}
	insert("success")
	insert("failed")
	runs, err = s.newFailedRuns(ctx)
	if err != nil {
		t.Fatal(err)
	}
	s.evalBackupFailed(ctx, r, runs, evalNow)
	if got := statuses(t, database, r.ID); !equalStrings(got, []string{"fired"}) {
		t.Fatalf("history = %v", got)
	}
}

func TestMissedBackup(t *testing.T) {
	at := func(v string) time.Time {
		parsed, err := time.Parse(time.RFC3339, v)
		if err != nil {
			t.Fatal(err)
		}
		return parsed
	}
	tests := []struct {
		name, schedule, zone string
		start                string
		took                 time.Duration
		changed              string
		wantDue, wantAlert   string // the alert comes right after wantAlert
	}{
		// 2026-12-25 is a Friday.
		{name: "weekdays, over the weekend", schedule: "0 2 * * 1-5", start: "2026-12-25T02:00:00Z", took: 5 * time.Minute,
			wantDue: "2026-12-28T02:00:00Z", wantAlert: "2026-12-28T08:05:00Z"},
		{name: "weekdays, Friday missed", schedule: "0 2 * * 1-5", start: "2026-12-24T02:00:00Z", took: 5 * time.Minute,
			wantDue: "2026-12-25T02:00:00Z", wantAlert: "2026-12-25T08:05:00Z"},
		{name: "office hours, over the weekend", schedule: "0 8-18 * * 1-5", start: "2026-12-25T18:00:00Z", took: 5 * time.Minute,
			wantDue: "2026-12-28T08:00:00Z", wantAlert: "2026-12-28T08:20:00Z"},
		{name: "office hours, over the night", schedule: "0 8-18 * * *", start: "2026-12-25T18:00:00Z", took: 5 * time.Minute,
			wantDue: "2026-12-26T08:00:00Z", wantAlert: "2026-12-26T08:20:00Z"},
		{name: "office hours, last run of the day missed", schedule: "0 8-18 * * *", start: "2026-12-25T17:00:00Z", took: 5 * time.Minute,
			wantDue: "2026-12-25T18:00:00Z", wantAlert: "2026-12-25T18:20:00Z"},
		{name: "daily", schedule: "0 2 * * *", start: "2026-12-25T02:00:00Z", took: 5 * time.Minute,
			wantDue: "2026-12-26T02:00:00Z", wantAlert: "2026-12-26T08:05:00Z"},
		{name: "daily, run longer than the grace", schedule: "0 2 * * *", start: "2026-12-25T02:00:00Z", took: 7 * time.Hour,
			wantDue: "2026-12-26T02:00:00Z", wantAlert: "2026-12-26T15:00:00Z"},
		{name: "daily, run by hand over the due time", schedule: "0 2 * * *", start: "2026-12-25T01:00:00Z", took: 3 * time.Hour,
			wantDue: "2026-12-26T02:00:00Z", wantAlert: "2026-12-26T10:00:00Z"},
		{name: "office hours after a run longer than the gap", schedule: "0 8-18 * * 1-5", start: "2026-12-25T18:00:00Z", took: 10 * time.Hour,
			wantDue: "2026-12-28T08:00:00Z", wantAlert: "2026-12-28T09:15:00Z"},
		{name: "hourly", schedule: "0 * * * *", start: "2026-12-25T10:00:00Z", took: time.Minute,
			wantDue: "2026-12-25T11:00:00Z", wantAlert: "2026-12-25T11:16:00Z"},
		{name: "every 10 minutes", schedule: "*/10 * * * *", start: "2026-12-25T10:00:00Z", took: time.Minute,
			wantDue: "2026-12-25T10:10:00Z", wantAlert: "2026-12-25T10:26:00Z"},
		{name: "weekly", schedule: "0 3 * * 0", start: "2026-12-20T03:00:00Z", took: 10 * time.Minute,
			wantDue: "2026-12-27T03:00:00Z", wantAlert: "2026-12-28T21:10:00Z"},
		{name: "monthly", schedule: "0 4 1 * *", start: "2026-12-01T04:00:00Z", took: 10 * time.Minute,
			wantDue: "2027-01-01T04:00:00Z", wantAlert: "2027-01-08T04:10:00Z"},
		{name: "29 February", schedule: "0 2 29 2 *", start: "2024-02-29T02:00:00Z", took: 5 * time.Minute,
			wantDue: "2028-02-29T02:00:00Z", wantAlert: "2028-03-07T02:05:00Z"},
		{name: "every 10 minutes on 29 February", schedule: "*/10 * 29 2 *", start: "2026-12-28T02:40:00Z", took: time.Minute,
			wantDue: "2028-02-29T00:00:00Z", wantAlert: "2028-02-29T00:16:00Z"},
		{name: "never ran", schedule: "0 2 * * *", start: "2026-12-25T12:00:00Z",
			wantDue: "2026-12-26T02:00:00Z", wantAlert: "2026-12-26T08:00:00Z"},
		{name: "schedule changed after the new time of day", schedule: "0 9 * * *", start: "2026-12-25T02:00:00Z", took: 5 * time.Minute,
			changed: "2026-12-25T10:00:00Z", wantDue: "2026-12-26T09:00:00Z", wantAlert: "2026-12-26T15:05:00Z"},
		{name: "schedule changed before the last run", schedule: "0 2 * * *", start: "2026-12-25T02:00:00Z", took: 5 * time.Minute,
			changed: "2026-12-20T10:00:00Z", wantDue: "2026-12-26T02:00:00Z", wantAlert: "2026-12-26T08:05:00Z"},
		{name: "time zone", schedule: "0 2 * * *", zone: "Asia/Tokyo", start: "2026-12-24T17:00:00Z", took: 5 * time.Minute,
			wantDue: "2026-12-25T17:00:00Z", wantAlert: "2026-12-25T23:05:00Z"},
		// 2027-10-31: 03:00 CEST becomes 02:00 CET.
		{name: "night the clock falls back", schedule: "30 2 * * *", zone: "Europe/Vienna", start: "2027-10-30T00:30:00Z", took: 10 * time.Minute,
			wantDue: "2027-10-31T00:30:00Z", wantAlert: "2027-10-31T06:40:00Z"},
		{name: "after the night the clock fell back", schedule: "30 2 * * *", zone: "Europe/Vienna", start: "2027-10-31T00:30:00Z", took: 10 * time.Minute,
			wantDue: "2027-11-01T01:30:00Z", wantAlert: "2027-11-01T07:40:00Z"},
		{name: "hourly while the clock falls back", schedule: "0 * * * *", zone: "Europe/Vienna", start: "2027-10-31T00:00:00Z", took: time.Minute,
			wantDue: "2027-10-31T01:00:00Z", wantAlert: "2027-10-31T01:16:00Z"},
		// 2027-03-28: 02:00 CET becomes 03:00 CEST, the next run is 23.5 hours later.
		{name: "night the clock goes forward", schedule: "30 2 * * *", zone: "Europe/Vienna", start: "2027-03-27T01:30:00Z", took: 10 * time.Minute,
			wantDue: "2027-03-28T01:00:00Z", wantAlert: "2027-03-28T07:02:30Z"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			loc, err := time.LoadLocation(tt.zone)
			if err != nil {
				t.Fatal(err)
			}
			last := lastBackup{start: at(tt.start), end: at(tt.start).Add(tt.took)}
			var changed time.Time
			if tt.changed != "" {
				changed = at(tt.changed)
			}
			alert := at(tt.wantAlert).In(loc)
			for _, now := range []time.Time{last.end.In(loc), at(tt.wantDue).In(loc), alert} {
				if due, missed := missedBackup(tt.schedule, last, changed, now); missed || !due.Equal(at(tt.wantDue)) {
					t.Errorf("at %s: due %s, missed %v; want due %s, not missed", now, due, missed, tt.wantDue)
				}
			}
			if _, missed := missedBackup(tt.schedule, last, changed, alert.Add(time.Second)); !missed {
				t.Errorf("not missed after %s", tt.wantAlert)
			}
		})
	}
	for _, schedule := range []string{"not a schedule", "0 0 30 2 *"} {
		if _, missed := missedBackup(schedule, lastBackup{}, time.Time{}, evalNow); missed {
			t.Errorf("%q: missed a run it never has", schedule)
		}
	}
}

func TestMissedDailyBackupWithinDayAndGrace(t *testing.T) {
	day := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
	for hour := range 24 {
		for _, took := range []time.Duration{time.Minute, 3 * time.Hour, 20 * time.Hour, 30 * time.Hour} {
			start := day.Add(time.Duration(hour) * time.Hour)
			last := lastBackup{start: start, end: start.Add(took)}
			if _, missed := missedBackup("0 2 * * *", last, time.Time{}, last.end.Add(30*time.Hour+time.Second)); !missed {
				t.Errorf("run at %s for %s: no alert a day and the grace after it ended", start, took)
			}
		}
	}
}

func backupJob(t *testing.T, database *sql.DB, schedule string, created time.Time) {
	t.Helper()
	if _, err := database.Exec(`INSERT INTO backup_jobs (name, target_type, schedule, created_at) VALUES ('nightly', 'local', ?, ?)`, schedule, created); err != nil {
		t.Fatal(err)
	}
}

func backupRun(t *testing.T, database *sql.DB, status string, start time.Time) {
	t.Helper()
	if _, err := database.Exec(`INSERT INTO backup_runs (job_id, job_name, status, started_at, finished_at)
		SELECT id, name, ?, ?, ? FROM backup_jobs`, status, start, start.Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}
}

func inUTC() *time.Location { return time.UTC }

func TestBackupMissedOverWeekend(t *testing.T) {
	s, database := newEvalService(t)
	s.SetSources(Sources{BackupZone: inUTC})
	r := eventRule(t, s, RuleInput{Kind: KindBackupMissed})
	friday := time.Date(2026, 12, 25, 2, 0, 0, 0, time.UTC)
	backupJob(t, database, "0 2 * * 1-5", friday.AddDate(0, 0, -7))
	backupRun(t, database, "success", friday)
	ctx := context.Background()
	eval := func(now time.Time, want ...string) {
		t.Helper()
		if err := s.evalBackupMissed(ctx, r, now); err != nil {
			t.Fatal(err)
		}
		if got := statuses(t, database, r.ID); !equalStrings(got, want) {
			t.Fatalf("%s: history = %v, want %v", now, got, want)
		}
	}
	monday := friday.AddDate(0, 0, 3)
	for now := friday.Add(time.Hour); now.Before(monday.Add(6 * time.Hour)); now = now.Add(time.Hour) {
		eval(now)
	}
	backupRun(t, database, "failed", monday)
	eval(monday.Add(7*time.Hour), "fired")
	var msg string
	if err := database.QueryRow(`SELECT message FROM alert_history WHERE rule_id = ?`, r.ID).Scan(&msg); err != nil {
		t.Fatal(err)
	}
	if want := "no successful run since 2026-12-25 02:05 (one was due at 2026-12-28 02:00)"; !strings.Contains(msg, want) {
		t.Fatalf("message = %q, want %q in it", msg, want)
	}
	eval(monday.Add(8*time.Hour), "fired")
	backupRun(t, database, "success_with_warnings", monday.Add(9*time.Hour))
	eval(monday.Add(10*time.Hour), "fired", "resolved")
}

func TestBackupMissedPausedJob(t *testing.T) {
	s, database := newEvalService(t)
	s.SetSources(Sources{BackupZone: inUTC})
	r := eventRule(t, s, RuleInput{Kind: KindBackupMissed})
	start := time.Date(2026, 12, 21, 2, 0, 0, 0, time.UTC)
	backupJob(t, database, "0 2 * * *", start.AddDate(0, 0, -7))
	backupRun(t, database, "success", start)
	ctx := context.Background()
	step := func(query string, now time.Time, want ...string) {
		t.Helper()
		if _, err := database.Exec(query); err != nil {
			t.Fatal(err)
		}
		if err := s.evalBackupMissed(ctx, r, now); err != nil {
			t.Fatal(err)
		}
		if got := statuses(t, database, r.ID); !equalStrings(got, want) {
			t.Fatalf("%s: history = %v, want %v", now, got, want)
		}
	}
	step(`UPDATE backup_jobs SET enabled = 0`, start.AddDate(0, 0, 3))
	step(`UPDATE backup_jobs SET enabled = 1, schedule_since = '2026-12-24 10:00:00'`, start.AddDate(0, 0, 3).Add(8*time.Hour))
	step(`UPDATE backup_jobs SET schedule = schedule`, start.AddDate(0, 0, 4).Add(7*time.Hour), "fired")
}

func TestBackupMissedOutlivesScheduleChanges(t *testing.T) {
	s, database := newEvalService(t)
	s.SetSources(Sources{BackupZone: inUTC})
	r := eventRule(t, s, RuleInput{Kind: KindBackupMissed})
	start := time.Date(2026, 12, 21, 2, 0, 0, 0, time.UTC)
	backupJob(t, database, "0 2 * * *", start.AddDate(0, 0, -7))
	backupRun(t, database, "success", start)
	ctx := context.Background()
	eval := func(now time.Time, want ...string) {
		t.Helper()
		if err := s.evalBackupMissed(ctx, r, now); err != nil {
			t.Fatal(err)
		}
		if got := statuses(t, database, r.ID); !equalStrings(got, want) {
			t.Fatalf("%s: history = %v, want %v", now, got, want)
		}
	}
	exec := func(query string) {
		t.Helper()
		if _, err := database.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	eval(start.AddDate(0, 0, 1).Add(8*time.Hour), "fired")
	exec(`UPDATE alert_history SET occurred_at = '2026-12-22 10:00:00'`)
	exec(`UPDATE backup_jobs SET schedule = '0 4 * * *', schedule_since = '2026-12-22 11:00:00'`)
	eval(start.AddDate(0, 0, 1).Add(10*time.Hour), "fired")

	exec(`UPDATE backup_jobs SET enabled = 0`)
	eval(start.AddDate(0, 0, 1).Add(17*time.Hour), "fired", "resolved")
	exec(`UPDATE backup_jobs SET enabled = 1, schedule_since = '2026-12-22 20:00:00'`)
	eval(start.AddDate(0, 0, 1).Add(19*time.Hour), "fired", "resolved", "fired")
	var msg string
	if err := database.QueryRow(`SELECT message FROM alert_history ORDER BY id DESC LIMIT 1`).Scan(&msg); err != nil {
		t.Fatal(err)
	}
	if want := "since 2026-12-21 02:05 (one was due at 2026-12-21 04:00)"; !strings.Contains(msg, want) {
		t.Fatalf("message = %q, want %q in it", msg, want)
	}
	backupRun(t, database, "success", start.AddDate(0, 0, 2).Add(2*time.Hour))
	eval(start.AddDate(0, 0, 2).Add(3*time.Hour), "fired", "resolved", "fired", "resolved")
}

func TestBackupMissedReadsOddRunTimes(t *testing.T) {
	tests := []struct {
		name, finished string
		want           []string
	}{
		{"offset with minutes, run was on time", "2026-12-25 07:50:00.5 +0545 +0545", nil},
		{"offset with minutes, run missed", "2026-12-24 07:50:00.5 +0545 +0545", []string{"fired"}},
		{"unreadable", "soon", []string{"fired"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, database := newEvalService(t)
			s.SetSources(Sources{BackupZone: inUTC})
			r := eventRule(t, s, RuleInput{Kind: KindBackupMissed})
			now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
			backupJob(t, database, "0 2 * * *", now.AddDate(0, 0, -7))
			if _, err := database.Exec(`INSERT INTO backup_runs (job_id, job_name, status, started_at, finished_at)
				SELECT id, name, 'success', ?, ? FROM backup_jobs`, tt.finished, tt.finished); err != nil {
				t.Fatal(err)
			}
			if err := s.evalBackupMissed(context.Background(), r, now); err != nil {
				t.Fatal(err)
			}
			if got := statuses(t, database, r.ID); !equalStrings(got, tt.want) {
				t.Fatalf("history = %v, want %v", got, tt.want)
			}
		})
	}
}

// An alert an older version raised without a missed run closes at the first
// evaluation after the update; one about a missed run stays.
func TestBackupMissedClosesWrongAlertsAfterUpdate(t *testing.T) {
	saturday := time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)
	tests := []struct {
		name, schedule string
		want           []string
	}{
		{"weekdays", "0 2 * * 1-5", []string{"fired", "resolved"}},
		{"daily", "0 2 * * *", []string{"fired"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			old, database := newEvalService(t)
			r := eventRule(t, old, RuleInput{Kind: KindBackupMissed})
			friday := saturday.Add(-31 * time.Hour)
			backupJob(t, database, tt.schedule, friday.AddDate(0, 0, -7))
			backupRun(t, database, "success", friday)
			ctx := context.Background()
			old.fireRule(ctx, r, target{name: "nightly"}, i18n.Msg("alert.backup_missed", "nightly", "2026-12-25 02:05", "24h0m0s"), 0, saturday)

			s := NewService(database, nil)
			if err := s.loadFiringState(ctx); err != nil {
				t.Fatal(err)
			}
			// No verdict before the scheduler's time zone is known.
			if err := s.evalBackupMissed(ctx, r, saturday); err != nil {
				t.Fatal(err)
			}
			if got := statuses(t, database, r.ID); !equalStrings(got, []string{"fired"}) {
				t.Fatalf("history without a time zone = %v", got)
			}
			s.SetSources(Sources{BackupZone: inUTC})
			for range 2 {
				if err := s.evalBackupMissed(ctx, r, saturday); err != nil {
					t.Fatal(err)
				}
			}
			if got := statuses(t, database, r.ID); !equalStrings(got, tt.want) {
				t.Fatalf("history = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestCertExpiry(t *testing.T) {
	s, database := newEvalService(t)
	r := eventRule(t, s, RuleInput{Kind: KindCertExpiry, Threshold: 14})
	set := func(days int) {
		list := []CertStatus{{Domain: "app.example.com", NotAfter: evalNow.Add(time.Duration(days) * 24 * time.Hour)}}
		s.certs.Store(&list)
	}
	ctx := context.Background()
	set(30)
	s.evalCerts(ctx, r, evalNow)
	set(10)
	s.evalCerts(ctx, r, evalNow)
	set(90)
	s.evalCerts(ctx, r, evalNow)
	if got := statuses(t, database, r.ID); !equalStrings(got, []string{"fired", "resolved"}) {
		t.Fatalf("history = %v", got)
	}
}

func TestOneShotNotRestoredAsFiring(t *testing.T) {
	s, database := newEvalService(t)
	r := eventRule(t, s, RuleInput{Kind: KindOOM})
	s.handleEvent(context.Background(), ev("oom", 0))

	restarted := NewService(database, nil)
	if err := restarted.loadFiringState(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, ok := restarted.firing.get(tkey{r.ID, "local", "web"}); ok {
		t.Fatal("one-shot alert restored as firing")
	}
	if _, ok := restarted.lastNotified.get(tkey{r.ID, "local", "web"}); !ok {
		t.Fatal("cooldown for one-shot alert not restored")
	}
}

func TestDefaultEventRules(t *testing.T) {
	database, err := dbtest.Open(filepath.Join(t.TempDir(), "defaults.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	s := NewService(database, nil)
	rules, err := s.ListRules(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{
		KindRestartLoop: true, KindOOM: true, KindContainerStopped: false, KindUnhealthy: false,
		KindHostOffline: true, KindDiskUsage: true, KindBackupFailed: true, KindBackupMissed: true,
		KindCertExpiry: true,
	}
	got := map[string]bool{}
	metric := 0
	for _, r := range rules {
		if r.Kind == KindMetric {
			metric++
			continue
		}
		if !r.Builtin {
			t.Errorf("default rule %q not builtin", r.Name)
		}
		got[r.Kind] = r.Enabled
	}
	if metric != 4 {
		t.Errorf("metric builtins = %d, want the 4 existing ones untouched", metric)
	}
	for k, enabled := range want {
		if e, ok := got[k]; !ok || e != enabled {
			t.Errorf("default %s: present=%v enabled=%v, want enabled=%v", k, ok, e, enabled)
		}
	}
	var notices int
	if err := database.QueryRow(`SELECT COUNT(*) FROM notices WHERE key = 'alerts.event-rules-added'`).Scan(&notices); err != nil {
		t.Fatal(err)
	}
	if notices != 0 {
		t.Errorf("fresh install got the upgrade notice")
	}
}

func TestEventRateLimitPerHost(t *testing.T) {
	s, database := newEvalService(t)
	r := eventRule(t, s, RuleInput{Kind: KindOOM})
	for i := 0; i < eventsPerSecond+20; i++ {
		s.handleEvent(context.Background(), ContainerEvent{
			HostID: "a1", HostName: "edge", Container: "c" + string(rune('a'+i%26)) + string(rune('a'+i/26)),
			Action: "oom", Time: evalNow,
		})
	}
	if got := len(statuses(t, database, r.ID)); got != eventsPerSecond {
		t.Fatalf("recorded %d events in one second, want %d", got, eventsPerSecond)
	}
	s.handleEvent(context.Background(), ContainerEvent{HostID: "a1", HostName: "edge", Container: "late", Action: "oom", Time: evalNow.Add(time.Second)})
	if got := len(statuses(t, database, r.ID)); got != eventsPerSecond+1 {
		t.Fatalf("next window not accepted: %d", got)
	}
}

func TestEventFieldsFromAgentsValidated(t *testing.T) {
	tests := []struct {
		name      string
		container string
		exitCode  string
		wantRows  int
		wantMsg   string
	}{
		{"docker name", "web-1.blue_x", "137", 1, "Container web-1.blue_x on edge was killed"},
		{"slack markup in name", "<!channel> <https://evil|reset>", "137", 0, ""},
		{"control character", "web\x1b[2J", "137", 0, ""},
		{"exit code garbage dropped", "db", "1; rm", 1, "Container db on edge was killed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, database := newEvalService(t)
			r := eventRule(t, s, RuleInput{Kind: KindOOM})
			s.handleEvent(context.Background(), ContainerEvent{
				HostID: "a1", HostName: "edge", Container: tt.container, ExitCode: tt.exitCode,
				Action: "oom", Time: evalNow,
			})
			var msgs []string
			rows, err := database.Query(`SELECT message FROM alert_history WHERE rule_id = ?`, r.ID)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			for rows.Next() {
				var m string
				if err := rows.Scan(&m); err != nil {
					t.Fatal(err)
				}
				msgs = append(msgs, m)
			}
			if len(msgs) != tt.wantRows || (tt.wantRows > 0 && !strings.HasPrefix(msgs[0], tt.wantMsg)) {
				t.Fatalf("history = %q, want %d row(s) starting %q", msgs, tt.wantRows, tt.wantMsg)
			}
		})
	}
}

func TestDieHistoryPrunedForQuietContainers(t *testing.T) {
	s, _ := newEvalService(t)
	r := eventRule(t, s, RuleInput{Kind: KindRestartLoop, Threshold: 3, DurationSeconds: 300})
	s.handleEvent(context.Background(), ev("die", 0, "0"))
	if s.dies.size() != 1 {
		t.Fatalf("dies = %d, want 1", s.dies.size())
	}
	s.expireRestartLoops(context.Background(), r, evalNow.Add(10*time.Minute))
	if s.dies.size() != 0 {
		t.Fatalf("die history of a quiet container kept: %v", s.dies)
	}
}

func TestValidateInputBounds(t *testing.T) {
	long := string(make([]byte, maxRuleField+1))
	tests := []struct {
		name string
		in   RuleInput
	}{
		{"restart window over a week", RuleInput{Name: "x", Kind: KindRestartLoop, ContainerFilter: "*", Threshold: 3, DurationSeconds: 8 * 24 * 3600}},
		{"metric lookback over a day", RuleInput{Name: "x", Kind: KindMetric, ContainerFilter: "*", Metric: "cpu_percent", Operator: "gt", Threshold: 1, DurationSeconds: 2 * 24 * 3600}},
		{"oversized scope", RuleInput{Name: "x", Kind: KindOOM, ContainerFilter: "*", ScopeTag: long}},
		{"unknown kind", RuleInput{Name: "x", Kind: "nope", ContainerFilter: "*"}},
	}
	for _, tt := range tests {
		if err := validateInput(tt.in); err == nil {
			t.Errorf("%s: accepted", tt.name)
		}
	}
}

func TestRuleChangesApplyToEventsAtOnce(t *testing.T) {
	database, err := dbtest.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	ctx := context.Background()
	s := NewService(database, nil)
	in := RuleInput{Name: "crash", Kind: KindContainerStopped, ContainerFilter: "*", Enabled: true}
	r, err := s.Create(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	die := ContainerEvent{HostID: "local", Container: "standalone", Action: "die", ExitCode: "3", Time: time.Now()}
	s.handleEvent(ctx, die)
	if got := statuses(t, database, r.ID); len(got) != 1 || got[0] != "fired" {
		t.Fatalf("new rule, event right after creating it: history %v", got)
	}

	in.Enabled = false
	if _, err := s.Update(ctx, r.ID, in); err != nil {
		t.Fatal(err)
	}
	die.Container = "other"
	s.handleEvent(ctx, die)
	if got := statuses(t, database, r.ID); len(got) != 1 {
		t.Fatalf("disabled rule still fired: history %v", got)
	}
}
