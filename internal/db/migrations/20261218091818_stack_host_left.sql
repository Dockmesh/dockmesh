-- stack_host_left
-- Why a stack from before the upgrade has no host yet. Empty while it
-- waits for its first decision and 'listing_failed' while it waits for a
-- host that could not be listed; 'several_hosts', 'no_host' and
-- 'deployed_elsewhere' once decided. Decided rows stay until the stack
-- gets a host, so admins can be told which stacks still need one. hosts
-- holds the host ids the outcome names, comma-separated.
ALTER TABLE stack_host_unrecorded ADD COLUMN outcome TEXT NOT NULL DEFAULT '';
ALTER TABLE stack_host_unrecorded ADD COLUMN hosts TEXT NOT NULL DEFAULT '';
