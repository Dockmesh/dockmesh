-- proxy_certificates
-- Certificates uploaded for proxy sites (internal CA, bought ones).
-- certificate is the PEM of the certificate and its chain; private_key is
-- the PEM key sealed with the secrets key and never returned by the API.
CREATE TABLE proxy_certificates (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    name        TEXT NOT NULL UNIQUE,
    certificate TEXT NOT NULL,
    private_key BLOB NOT NULL,
    key_changed_by TEXT NOT NULL DEFAULT '',
    key_changed_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    created_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
