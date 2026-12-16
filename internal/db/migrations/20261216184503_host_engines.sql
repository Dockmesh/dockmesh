-- host_engines
-- Which engine deploys the stacks of a host. The row '*' is the default for
-- hosts without their own: compose on a new install, classic on one that
-- existed before this migration and therefore has a user.
CREATE TABLE host_engines (
    host_id    TEXT PRIMARY KEY,
    engine     TEXT NOT NULL CHECK (engine IN ('classic', 'compose')),
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
INSERT INTO host_engines (host_id, engine)
SELECT '*', CASE WHEN EXISTS (SELECT 1 FROM users) THEN 'classic' ELSE 'compose' END;
