-- stack_host_unrecorded
-- Stacks that had no recorded host when this version first started. The
-- server records a host for them where their containers run on exactly
-- one host and removes each row once it has decided. The row '@scan' asks
-- the next start to fill the table: the stacks live on disk, not here.
-- Stacks created after the first successful start are never added, so a
-- stack without a host that the current API creates is never given one.
CREATE TABLE stack_host_unrecorded (
    stack     TEXT PRIMARY KEY,
    marked_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
INSERT INTO stack_host_unrecorded (stack) VALUES ('@scan');
