-- swarm_ui_objects
-- Secrets and configs created on a cluster's page. Every value is a
-- version with its own Swarm name (<name>_v<N>), since Docker can't change
-- the data of an object. value_sealed holds the base64 data, sealed with
-- the secrets key (configs only while encryption is on); it is emptied
-- once a version is gone from the Swarm. No foreign key to clusters: a
-- cluster removed from Dockmesh and added again keeps its objects.
CREATE TABLE swarm_objects (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    cluster_id  TEXT NOT NULL,
    kind        TEXT NOT NULL CHECK (kind IN ('secret', 'config')),
    name        TEXT NOT NULL,
    created_by  TEXT NOT NULL DEFAULT '',
    created_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    deleted_at  DATETIME
);
CREATE UNIQUE INDEX swarm_objects_live ON swarm_objects (cluster_id, kind, name) WHERE deleted_at IS NULL;

CREATE TABLE swarm_object_versions (
    object_id    INTEGER NOT NULL REFERENCES swarm_objects (id) ON DELETE CASCADE,
    version      INTEGER NOT NULL,
    swarm_name   TEXT NOT NULL,
    swarm_id     TEXT NOT NULL DEFAULT '',
    value_sealed TEXT NOT NULL DEFAULT '',
    state        TEXT NOT NULL CHECK (state IN ('active', 'retiring', 'gone')),
    created_by   TEXT NOT NULL DEFAULT '',
    created_at   DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (object_id, version)
);
