-- stack_replicas_kept
-- Stacks the compose engine adopted from the classic engine. Their
-- services keep the number of containers they run, as under classic,
-- until someone lets the stack follow scale and deploy.replicas of the
-- file. Every other stack on the compose engine follows the file.
CREATE TABLE stack_replicas_kept (
    stack      TEXT PRIMARY KEY,
    adopted_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
