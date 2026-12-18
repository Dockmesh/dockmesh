-- stack_unfinished
-- Operations that replace a stack's containers on a host (deploy, scale,
-- rolling update, image update), from their start until they succeed. A
-- row with an error failed halfway; one without ended_at outlived the
-- process that ran it.
CREATE TABLE stack_unfinished (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    host_id    TEXT NOT NULL,
    stack      TEXT NOT NULL,
    op         TEXT NOT NULL,
    started_at DATETIME NOT NULL,
    ended_at   DATETIME,
    error      TEXT NOT NULL DEFAULT ''
);
CREATE INDEX stack_unfinished_stack ON stack_unfinished (host_id, stack);
