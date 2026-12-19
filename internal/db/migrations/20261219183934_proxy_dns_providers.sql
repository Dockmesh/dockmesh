-- proxy_dns_providers
-- DNS provider accounts for the ACME DNS-01 challenge. config holds the
-- fields that are not secret; secret is the JSON of the secret fields,
-- sealed with the secrets key and never returned by the API.
CREATE TABLE proxy_dns_providers (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    name       TEXT NOT NULL UNIQUE,
    provider   TEXT NOT NULL,
    config     TEXT NOT NULL DEFAULT '{}',
    secret     BLOB NOT NULL,
    zone       TEXT NOT NULL DEFAULT '',
    wildcards  TEXT NOT NULL DEFAULT '[]',
    resolvers  TEXT NOT NULL DEFAULT '[]',
    expires_at DATETIME,
    secret_changed_by TEXT NOT NULL DEFAULT '',
    secret_changed_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
