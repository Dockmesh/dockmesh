-- image_update_results
-- Last result of the image-update watcher per host (or Swarm cluster) and
-- image ref, so a restart neither forgets known updates nor notifies about
-- them again. notified_digest is the remote digest the bell was last
-- raised for. The single-host results before this table were all checks
-- of the server's own daemon and carry over as host "local".
CREATE TABLE image_update_results (
    target_kind      TEXT NOT NULL,
    target_id        TEXT NOT NULL,
    image            TEXT NOT NULL,
    update_available INTEGER NOT NULL DEFAULT 0,
    local_digest     TEXT NOT NULL DEFAULT '',
    remote_digest    TEXT NOT NULL DEFAULT '',
    platform         TEXT NOT NULL DEFAULT '',
    via_host         INTEGER NOT NULL DEFAULT 0,
    error            TEXT NOT NULL DEFAULT '',
    notified_digest  TEXT NOT NULL DEFAULT '',
    checked_at       DATETIME NOT NULL,
    PRIMARY KEY (target_kind, target_id, image)
);
INSERT INTO image_update_results
    (target_kind, target_id, image, update_available, local_digest, remote_digest, error, notified_digest, checked_at)
SELECT 'host', 'local', image, update_available, local_digest, remote_digest, error, notified_digest, checked_at
  FROM image_update_checks;
DROP TABLE image_update_checks;
