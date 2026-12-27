-- An image its host's or cluster's last successful check did not see. The
-- row stays, so an update already announced isn't announced again when the
-- image comes back.
ALTER TABLE image_update_results ADD COLUMN gone INTEGER NOT NULL DEFAULT 0;
