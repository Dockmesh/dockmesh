-- image_update_min_age
-- First-seen times of the remote digest and of a newer version tag, from
-- which the minimum age before an update is announced counts. NULL for
-- results stored before: those updates were announced at once and stay so.
-- min_age_days is the container's own minimum age, -1 for the global one.
ALTER TABLE image_update_results ADD COLUMN remote_seen_at DATETIME;
ALTER TABLE image_update_results ADD COLUMN min_age_days INTEGER NOT NULL DEFAULT -1;
ALTER TABLE image_update_results ADD COLUMN newer_tag TEXT NOT NULL DEFAULT '';
ALTER TABLE image_update_results ADD COLUMN newer_tag_seen_at DATETIME;
ALTER TABLE image_update_results ADD COLUMN notified_tag TEXT NOT NULL DEFAULT '';
