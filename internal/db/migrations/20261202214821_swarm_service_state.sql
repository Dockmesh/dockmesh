-- swarm_service_state
-- What Dockmesh last set for a service of a stack on a Swarm cluster, next
-- to the spec hash label on the service itself: the replica count it
-- deployed or scaled to (the spec hash leaves replicas out) and the spec
-- hash of a running spec the user chose to keep after it was changed
-- outside Dockmesh. A missing row means Dockmesh recorded nothing yet.
CREATE TABLE swarm_service_state (
    stack_name TEXT     NOT NULL,
    service    TEXT     NOT NULL,
    cluster_id TEXT     NOT NULL,
    replicas   INTEGER,
    kept_hash  TEXT     NOT NULL DEFAULT '',
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (stack_name, service)
);
