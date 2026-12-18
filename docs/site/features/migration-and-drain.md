---
title: Migration and drain
description: Move a stack with its named volumes to another host, or empty a host by migrating its stacks, and what these operations do not move.
---

A migration moves one stack to another host, with the data in its named volumes. A drain migrates every stack deployed on one host; it doesn't start while one of them has named volumes.

> **Warning:** Bind-mounted host paths aren't moved: the target starts the containers with whatever is at those paths there. Copy that data yourself before the migration. Files that belong to the stack directory are sent with the deploy ([Stacks](../concepts/stacks.md)), but don't rely on that for data.

## Which stacks can be migrated

A stack can be migrated when it is deployed. Its named volumes are copied to the target while the stack is stopped, read back and compared, and the source keeps its volumes until you finalise the migration. Anonymous volumes (a container path without a name) start empty on the target. A migration is refused when a volume

- is `external` and doesn't exist on the target (external volumes are never copied),
- uses a driver other than `local` or driver options,
- belongs to a Swarm stack or another stack,
- isn't `external` and already exists on the target under the same name.

An agent that is too old to transfer volumes has to be updated first. Free space for the volume data isn't checked, so make sure the target has enough.

The volumes are checked as the `named_volumes` preflight check in the dialog, again when the migration starts and again before the copy. A migration started through the API with such a volume ends as `failed` in `preflight`, and the stack keeps running on the source.

Stacks whose containers on the source are Docker Swarm tasks are refused with `409 Conflict`: Swarm places tasks itself, so drain the node in Swarm (`docker node update --availability drain`) or add a placement constraint to the compose file instead. On a host that is a Swarm node, a stack with no running container there is refused as well, since it may be a Swarm stack; start it on the host first. The preflight lists this as the `swarm` check, and the drain plan marks such stacks as not movable with the same reason.

## Migrate a stack

An assignment on the stack that names a host covers the stack only on that host, so it stops applying once the stack runs on the target; assignments on the stack without a host follow it.

1. Open the stack and click **Migrate** in the header. The button appears when you can deploy the stack and Dockmesh has more than one host.
2. Pick the **Target host**. Dockmesh runs the **Pre-flight checks** and shows the result.
3. If all checks pass, click **Start migration**.

You need `stacks.migrate` on the stack on both hosts and `stacks.deploy` on the target. If the stack files were changed outside Dockmesh, you are asked to confirm the changes first, like a deploy does. The files are read once when the migration starts, including the ones `compose.yaml` names (`env_file`, `include`, …): the target, and the source if the migration is rolled back, get exactly these bytes, even if a file in the stack folder changes while the migration runs. A drain can't ask, so a stack with unconfirmed changes is refused and the drain pauses.

The migration runs in the background. The stack page shows the target and the current phase, the active-migration indicator in the top bar opens a list of running and recent migrations, and the host's **Migrations** tab lists the migrations involving it. A notification is posted when the migration completes or fails.

The target gets the same deploy as a manual one: global environment variables and the stack's default environment override are applied.

### Preflight checks

| Check | Passes when |
|---|---|
| `target_online` | The target host is reachable |
| `target_setup` | The target host is set up. Listed only while it shows **Waiting for setup** ([Add a host](./multi-host.md#add-a-host)) |
| `named_volumes` | Every named volume can be copied, or there is nothing to copy |
| `swarm` | The stack is not a Swarm stack |
| `no_concurrent` | No other migration of this stack is running |
| `source_online` | The source host is reachable |
| `source_metrics` | The source host's CPU and memory can be read |
| `target_capacity` | Free memory on the target is at least 1.2× the memory the stack needs |
| `target_cpu` | Free CPU cores on the target (cores minus cores in use) cover the cores the stack needs |
| `target_disk` | Free disk on the target is at least 1.1× the size of the images it still has to pull |
| `arch_match` | Both Docker daemons report the same platform, for example `linux/amd64`. If an agent is too old to report it, the check shows as not checked and doesn't block; update the agent to have it compared |
| `images` | The stack's compose file can be read and parsed. Images missing on the target are listed but don't fail the check |

The capacity checks look at the stack, not the whole source host. Each service counts with its declared reservation (`deploy.resources.reservations`, `mem_reservation`), else its limit (`deploy.resources.limits`, `mem_limit`, `cpus`), times its running containers; a service without either counts with the current usage of its containers on the source, from the last five minutes of metrics. Services with neither, and images whose size the source doesn't know, are left out and named in the check's detail; if nothing can be counted, the check shows as not checked, which doesn't block. Everything already running on the target, Swarm tasks included, counts as used. Ports and Docker version aren't checked up front, and missing images only produce a note. Problems there show up when the stack starts on the target.

### Phases

| Phase | What happens |
|---|---|
| `preflight` | The checks above run again |
| `preparing` | The compose file read at the start is parsed; images are pulled later, during the deploy |
| `pre_dump` | Optional pre-dump hook runs in a container on the source |
| `stopping` | The stack's containers are stopped and removed on the source |
| `syncing` | Named volumes are copied to the target and compared with the source |
| `starting` | The stack is deployed on the target from the files read at the start |
| `post_restore` | Optional post-restore hook runs on the target |
| `health_check` | Waits up to 5 minutes for every container to be running |
| `committing` | The stack is recorded as deployed on the target |

The stack is down from `stopping` until the target containers are running.

### When a migration fails

| Failed in | What Dockmesh does |
|---|---|
| `preflight`, `preparing`, `pre_dump` | Nothing to undo: the stack still runs on the source. |
| `stopping`, `syncing` | Removes the volumes it created on the target and deploys the stack on the source again. |
| `starting`, `post_restore`, `health_check`, `committing` | Stops the stack on the target, removes the volumes it created there, then deploys the stack on the source again. |

While Dockmesh restores the stack the status is `rolling_back`. If the source host is offline, it stays that way until the host is back. After a successful rollback it is `rolled_back`. A rollback of a running migration deploys the files read at its start. A rollback after a server restart, or of a completed migration, reads the stack files again, including the ones `compose.yaml` names; if any was changed outside Dockmesh in the meantime, it doesn't restart the source and the error says so. Review the files and deploy the stack on the source yourself.

A running migration can't be cancelled. Until it or its rollback has finished, other changes to the stack are refused with 409 `migration_active`. After a server restart, a migration that had not stopped the source yet ends as `failed` with the stack still running there. One that had stopped it is rolled back, and one that had already moved the stack is recorded as completed.

### Hooks

Hooks are read from the `migration` section of the stack's `.dockmesh.meta.json` (`pre_dump`, `post_restore`). A hook runs with `sh -c` in the first running container of the stack. The migration fails if the hook exits with a non-zero code (the end of its output goes to the server log, not to the migration error, which other stack viewers see), if no running container is found, or if the command can't be started. A failing `post_restore` rolls the migration back. A hook that runs longer than 30 minutes fails the migration; Docker can't stop it, so the command keeps running in its container. A git sync doesn't copy `.dockmesh.meta.json` from the repository, so hooks can't come from a push.

The migrate dialog shows a stack's hook commands with a **Run these commands** checkbox; **Start migration** stays disabled until it is ticked. The API needs `confirm_hooks` with the digest the preflight returns (`hooks.digest`); without it, or when the commands changed since the preflight, the migration is refused with 409 `hooks_unconfirmed` and nothing runs. A started migration runs the commands that were confirmed, even if the file changes while it runs.

### Roll back and clean up

A completed migration can be rolled back with `POST /api/v1/stacks/{name}/migrate/{id}/rollback`. Dockmesh stops the stack on the target and deploys it on the source again, with the source's data from before the migration. Data written on the target since then stays in the volumes there and is not copied back; remove those volumes by hand before you migrate the stack to that host again. It needs `stacks.migrate` on both hosts and `stacks.deploy` on the source. There is no button for this in the UI.

`DELETE /api/v1/stacks/{name}/migrate/{id}/source` finalises a migration: it stops leftover containers on the source and **deletes the volumes that were copied from there**. Once copied volumes are removed, the migration can't be rolled back. The source host must be online; otherwise the call succeeds but removes nothing. It needs `stacks.migrate` on both hosts and `volumes.delete` on the source, and is refused when the stack is deployed on another host than the target. It doesn't delete files. Until you finalise, the old volumes also stop the stack from being migrated back to that host.

## Drain a host

A drain migrates every stack deployed on a host to the other online hosts.

1. Open the host and click **Drain…** in the header, or **Plan drain…** on the **Maintenance** tab.
2. Review the plan: each stack with its proposed target, and the hook commands of every stack that has any.
3. If hook commands are listed, tick **Run these commands**.
4. Click **Begin drain**. The button is only enabled when the plan has room for every stack and listed hook commands are confirmed.

The host must be online. The server's own host has no drain button. Draining needs `hosts.update` on every host, not only this one, `stacks.migrate` on each stack on this host and its target, `stacks.deploy` on the target, and for each stack with hook commands the right to deploy it or to read container environments on this host, since the commands are shown for confirmation. Stacks with named volumes, Swarm stacks and stacks no host has room for are listed as blocked, and the drain doesn't start while there is one (409 `drain_blocked`). Move stacks with volumes with **Migrate** first.

### How the plan is made

Each stack is assumed to need 500 MB, whatever it actually uses. The candidates are the other online hosts whose disk usage can be read, the server included. Stacks are assigned one by one to the candidate with the most free disk, and that host's free space is reduced by 500 MB each time. A stack doesn't fit if the chosen host has less than 550 MB free. You can't pick targets per stack.

### What happens during a drain

- Starting the drain makes the plan again on the server. Through the API, every stack in it with hook commands needs its digest in `confirm_hooks` (stack name to `entries[].hooks.digest` from the plan), otherwise the drain is refused with 409 `hooks_unconfirmed`. Stacks migrate one at a time, in the order of the plan.
- If a migration fails or can't start, the drain pauses and waits. Resuming continues with the next stack; the failed one isn't tried again. Resume or abort it with `POST /api/v1/hosts/{id}/drain/{drain_id}/resume` or `/abort`; `/pause` pauses it before the next stack. There are no buttons for pause, resume or abort in the UI.
- A drain doesn't mark the host as unschedulable. You can still deploy to it during and after the drain.
- Stacks aren't moved back afterwards. Migrate them back one by one if you want them on the original host.
- Drains don't survive a server restart.

See also [Multi-host](./multi-host.md) and [Backups](../operations/backups.md).
