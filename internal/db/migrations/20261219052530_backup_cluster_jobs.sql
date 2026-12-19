-- backup_cluster_jobs
-- A backup job runs on one host (host_id) or on a Swarm cluster
-- (cluster_id, host_id ''). '' keeps meaning "host job", so no existing row
-- changes. shared_volumes lists volumes the job treats as shared storage
-- although their driver looks node-local.
ALTER TABLE backup_jobs ADD COLUMN cluster_id TEXT NOT NULL DEFAULT ''
    CHECK (cluster_id = '' OR COALESCE(host_id, '') = '');
ALTER TABLE backup_jobs ADD COLUMN shared_volumes TEXT NOT NULL DEFAULT '[]';
ALTER TABLE backup_runs ADD COLUMN cluster_id TEXT NOT NULL DEFAULT '';

-- The copies a run of a cluster job planned and archived: one per node for
-- a node-local volume, one for shared storage.
CREATE TABLE backup_run_copies (
    run_id     INTEGER NOT NULL REFERENCES backup_runs(id) ON DELETE CASCADE,
    volume     TEXT NOT NULL,
    class      TEXT NOT NULL,
    node_id    TEXT NOT NULL DEFAULT '',
    node_name  TEXT NOT NULL DEFAULT '',
    host_id    TEXT NOT NULL DEFAULT '',
    entry      TEXT NOT NULL,
    size_bytes INTEGER NOT NULL DEFAULT 0,
    sha256     TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (run_id, entry)
);
