-- backup_stop_services
-- stop_services scales the stack's replicated services to 0 during a run
-- of a cluster job. backup_run_scaled holds each count before the run
-- scaled it down, so a crash mid-run can be repaired at the next start.
-- It has no foreign key: retention may delete the run while a service it
-- left at 0 still waits for its scale-back.
ALTER TABLE backup_jobs ADD COLUMN stop_services INTEGER NOT NULL DEFAULT 0;

CREATE TABLE backup_run_scaled (
    run_id      INTEGER NOT NULL,
    cluster_id  TEXT NOT NULL,
    stack       TEXT NOT NULL,
    service     TEXT NOT NULL,
    -- Swarm id of the service: a service recreated under the same name
    -- is not the one the run stopped.
    service_id  TEXT NOT NULL DEFAULT '',
    replicas    INTEGER NOT NULL,
    -- pending: the scale-back is left to the repair pass (the run was
    -- interrupted, or its own scale-back failed).
    pending     INTEGER NOT NULL DEFAULT 0,
    restored_at TIMESTAMP,
    PRIMARY KEY (run_id, service)
);
