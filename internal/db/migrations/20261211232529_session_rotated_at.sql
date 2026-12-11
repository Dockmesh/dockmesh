-- When the refresh token was last rotated. NULL until a session's first
-- refresh after the upgrade.
ALTER TABLE sessions ADD COLUMN rotated_at DATETIME;
