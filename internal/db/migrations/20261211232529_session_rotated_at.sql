-- session_rotated_at
-- rotated_at is NULL until a session's first refresh after the upgrade.
-- replayed says whether the spent token of the last rotation was used
-- again, replay_streak how many rotations in a row that happened to.
ALTER TABLE sessions ADD COLUMN rotated_at DATETIME;
ALTER TABLE sessions ADD COLUMN replayed INTEGER NOT NULL DEFAULT 0;
ALTER TABLE sessions ADD COLUMN replay_streak INTEGER NOT NULL DEFAULT 0;
