-- backup_schedule_since
-- When the job's schedule took effect: set when the expression changes, the
-- job is switched on again or the backup time zone changes. The "Backup
-- overdue" alert expects no run from before it. NULL: unchanged since this
-- version was installed.
ALTER TABLE backup_jobs ADD COLUMN schedule_since DATETIME;
