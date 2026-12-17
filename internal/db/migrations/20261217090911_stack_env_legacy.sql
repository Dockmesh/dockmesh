-- stack_env_legacy
-- Stacks whose .env keeps the legacy reading (everything after = taken
-- literally) because docker compose's rules read it differently. The row
-- '@scan' asks the server to find those stacks once, at its next start;
-- it can't be done here because .env may be encrypted. A new install has
-- no stacks yet, so the scan finds nothing there.
CREATE TABLE stack_env_legacy (
    stack     TEXT PRIMARY KEY,
    marked_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
INSERT INTO stack_env_legacy (stack) VALUES ('@scan');
