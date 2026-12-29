package backup

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/dockmesh/dockmesh/internal/cronsched"
	"github.com/dockmesh/dockmesh/internal/notifications"
	"github.com/robfig/cron/v3"
)

// TimezoneSetting names the IANA time zone schedules are evaluated in.
// Empty means the server's own time zone.
const TimezoneSetting = "backups.timezone"

// ErrJobRunning is returned when a job is started while it still runs.
var ErrJobRunning = errors.New("this job is already running")

func newCron(loc *time.Location) *cron.Cron {
	return cron.New(cron.WithLocation(loc))
}

// CheckTimezone validates a value for TimezoneSetting.
func CheckTimezone(name string) error {
	if name == "" {
		return nil
	}
	if _, err := time.LoadLocation(name); err != nil {
		return fmt.Errorf("unknown time zone %q (use an IANA name such as Europe/Berlin)", name)
	}
	return nil
}

// ScheduleInfo describes the time zone backup schedules run in.
type ScheduleInfo struct {
	Timezone       string `json:"timezone"`
	Source         string `json:"source"` // "setting" | "server"
	ServerTimezone string `json:"server_timezone"`
}

func (s *Service) ScheduleInfo() ScheduleInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	info := ScheduleInfo{Timezone: s.tzName, Source: "setting", ServerTimezone: serverTimezone()}
	if info.Timezone == "" {
		info.Timezone, info.Source = info.ServerTimezone, "server"
	}
	return info
}

// SetTimezone switches the scheduler to the named zone ("" = server time
// zone) and re-registers every job. Runs in progress continue.
func (s *Service) SetTimezone(ctx context.Context, name string) error {
	loc := time.Local
	if name != "" {
		l, err := time.LoadLocation(name)
		if err != nil {
			return CheckTimezone(name)
		}
		loc = l
	}
	s.mu.Lock()
	old := s.cron
	s.tzName = name
	s.cron = newCron(loc)
	s.entryIDs = make(map[int64]cron.EntryID)
	if s.started {
		s.cron.Start()
	}
	s.mu.Unlock()
	old.Stop()
	return s.scheduleAll(ctx)
}

// ChangeTimezone is SetTimezone for a changed setting. Runs a different zone
// puts before the change were never due, so every schedule starts anew.
func (s *Service) ChangeTimezone(ctx context.Context, name string) error {
	if err := CheckTimezone(name); err != nil {
		return err
	}
	zone := name
	if zone == "" {
		zone = serverTimezone()
	}
	var err error
	if zone != s.ScheduleInfo().Timezone {
		err = s.store.restartSchedules(ctx)
	}
	return errors.Join(err, s.SetTimezone(ctx, name))
}

// Location is the time zone schedules run in.
func (s *Service) Location() *time.Location {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cron.Location()
}

// FailInterruptedRuns fails the runs a previous process left in state
// running. Call it at boot, before any run of this process starts.
func (s *Service) FailInterruptedRuns(ctx context.Context) {
	if n, err := s.store.failInterruptedRuns(ctx); err != nil {
		slog.Warn("backup: reconcile interrupted runs", "err", err)
	} else if n > 0 {
		slog.Warn("backup: marked runs interrupted by a restart as failed", "count", n)
	}
}

// Start schedules the enabled jobs.
func (s *Service) Start(ctx context.Context) error {
	s.mu.Lock()
	s.started = true
	s.cron.Start()
	s.mu.Unlock()
	return s.scheduleAll(ctx)
}

func (s *Service) scheduleAll(ctx context.Context) error {
	jobs, err := s.store.listJobs(ctx)
	if err != nil {
		return err
	}
	for i := range jobs {
		if err := s.schedule(&jobs[i]); err != nil {
			slog.Warn("backup: schedule job", "job", jobs[i].Name, "err", err)
		}
	}
	return nil
}

// Stop cancels runs in progress (their post-hooks still run and the runs
// are recorded as failed) and waits briefly for them to finish.
func (s *Service) Stop() {
	s.mu.Lock()
	c := s.cron
	s.stopping = true
	s.mu.Unlock()
	s.cancelRun()
	stopped := c.Stop()
	done := make(chan struct{})
	go func() {
		<-stopped.Done()
		s.runs.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Minute):
		slog.Warn("backup: runs still in progress at shutdown")
	}
}

// schedule (re)registers a job's cron entry.
func (s *Service) schedule(j *Job) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if id, ok := s.entryIDs[j.ID]; ok {
		s.cron.Remove(id)
		delete(s.entryIDs, j.ID)
	}
	if !j.Enabled || j.Schedule == "" {
		return nil
	}
	sched, err := cronsched.Parse(j.Schedule)
	if err != nil {
		return err
	}
	jobID, name := j.ID, j.Name
	s.entryIDs[j.ID] = s.cron.Schedule(sched, cron.FuncJob(func() { s.runScheduled(jobID, name) }))
	return nil
}

func (s *Service) unschedule(id int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cid, ok := s.entryIDs[id]; ok {
		s.cron.Remove(cid)
		delete(s.entryIDs, id)
	}
}

func (s *Service) runScheduled(jobID int64, name string) {
	if !s.claim(jobID) {
		if s.exec.waitingForHost(jobID) {
			slog.Info("backup: scheduled run skipped, the previous run waits for its agent", "job", name)
			return
		}
		slog.Warn("backup: scheduled run skipped, the previous run is still in progress", "job", name)
		s.notifySkipped(jobID, name)
		return
	}
	defer s.release(jobID)
	s.runs.Add(1)
	defer s.runs.Done()
	job, err := s.store.getJob(s.runCtx, jobID)
	if err != nil {
		return
	}
	_, _ = s.exec.Run(withHostWait(s.runCtx), job)
}

// notifySkipped tells the job's audience that a scheduled run did not
// start, addressed like the job's run notifications.
func (s *Service) notifySkipped(jobID int64, name string) {
	n := s.exec.notifs
	if n == nil {
		return
	}
	job, err := s.store.getJob(s.runCtx, jobID)
	if err != nil {
		slog.Warn("backup: skipped run not notified", "job", name, "err", err)
		return
	}
	in := jobNotification(job)
	in.Kind, in.Severity = notifications.KindBackupFail, notifications.SevWarning
	in.Title = "Backup skipped: " + job.Name
	in.Body = "The scheduled run was skipped because the previous run of this job is still in progress."
	in.Link = "/backups"
	if _, err := n.Emit(s.runCtx, in); err != nil {
		slog.Warn("backup: skipped run not notified", "job", name, "err", err)
	}
}

func (s *Service) nextRun(jobID int64) *time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, ok := s.entryIDs[jobID]
	if !ok {
		return nil
	}
	next := s.cron.Entry(id).Next
	if next.IsZero() {
		return nil
	}
	return &next
}

// claim marks a job as running; false if it already is.
func (s *Service) claim(jobID int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopping || s.running[jobID] {
		return false
	}
	s.running[jobID] = true
	return true
}

func (s *Service) release(jobID int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.running, jobID)
}

// serverTimezone names the zone cron falls back to, for display.
func serverTimezone() string {
	if tz := strings.TrimPrefix(os.Getenv("TZ"), ":"); tz != "" {
		return tz
	}
	if b, err := os.ReadFile("/etc/timezone"); err == nil {
		if tz := strings.TrimSpace(string(b)); tz != "" {
			return tz
		}
	}
	if p, err := os.Readlink("/etc/localtime"); err == nil {
		if i := strings.Index(p, "zoneinfo/"); i >= 0 {
			return p[i+len("zoneinfo/"):]
		}
	}
	return time.Local.String()
}
