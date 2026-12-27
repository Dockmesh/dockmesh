---
title: Backups and restore
description: Back up volumes, stacks and the Dockmesh server itself to local disk, S3, SFTP, SMB or WebDAV, and restore them.
---

Dockmesh runs backup jobs on a cron schedule and writes each run as one gzipped tar archive to a backup target. Archives can be encrypted with the server's age key. Everything lives under **Backups** in the sidebar, which has three tabs: **Jobs**, **Runs** and **Targets**.

Dockmesh backs up nothing by default. Create at least one job for the server itself (see [Disaster recovery](./disaster-recovery.md)) and one per stack or volume that holds data you care about.

To keep archives off the server, write them to an S3 bucket or another remote target (see [Targets](#targets)). To get data back from a run, see [Restore](#restore).

## Sources

Each job has exactly one source. To back up three stacks, create three jobs.

| Source | Wizard label | What goes into the archive |
|---|---|---|
| `system` | **Whole dockmesh** | A consistent copy of the SQLite database (`VACUUM INTO`), the stacks directory and the data directory (keys, JWT secret, PKI, audit genesis). Left out: `<data>/backups`, leftovers of an earlier system restore and the database snapshots taken before migrations. No Docker volumes. |
| `stack` | **Single stack** | Every file in the stack directory on the server, with owners, modes and times, plus every volume declared under the top-level `volumes:` of the stack's `compose.yaml`, each as a nested tar. With an environment override (`compose.<env>.yaml`), the volumes it declares are included too: the override the last successful deploy named, else the stack's default override. Variables in volume names resolve with the stack's `.env` (also when it is stored encrypted) and the global variables, as on deploy. `external` volumes and volumes with a fixed `name:` are included; anonymous volumes are not. |
| `volume` | **Single volume** | The contents of one Docker volume. |

A stack backup contains bind-mounted host paths only when they are inside the stack directory on the server. Relative bind mounts (`./data:/data`) of a stack on the server's own host resolve there, so their data is in the archive; on an agent host they resolve to the agent's copy of the stack directory, which is not backed up. Files the server can't read itself, such as a database directory the container created as its own user with mode 0700, are read through a short-lived `busybox:1.38` helper container (pinned by digest) that mounts only the stack directory, read-only. A restore gives files of other users or groups back their owner, group, mode and times through the same helper; archives taken before Dockmesh recorded owners restore as before. Setuid and setgid bits are not restored. Since a stack backup holds bind-mounted data the server itself can't read, treat the permissions to download and restore backups as access to that data. Containers are not stopped while the archive is written, so a database that is busy writing can end up inconsistent. Use a [hook](#hooks) to dump it first.

A stack run fails when the compose file can't be parsed or one of its volumes can't be archived. Verification and restore check that every volume the stack had is in the archive.

### Which host a job runs on

Every job runs on one host. The wizard picks it from the source:

- A **volume** job runs on the host you pick; the wizard then lists that host's volumes. Changing the host of an existing job asks for the volume again.
- A **stack** job runs on the host the stack is deployed on. The wizard shows that host and doesn't let you change it. A stack that isn't deployed can't be backed up. Through the API, a stack job sent without `host_id` gets its deployment host. A stack deployed to a Swarm cluster gets a cluster job instead ([Swarm clusters](#swarm-clusters)).
- A **system** job always runs on the server host.

The wizard only offers hosts on which you may create (or, when editing, change) backup jobs. When a job is saved with a new host or source, the server checks that the host exists, that the volume exists on it, and that the stack is deployed there, and rejects the job otherwise.

### Swarm clusters

A stack deployed to a Swarm cluster, or a volume of such a stack, is backed up by a **cluster job**. The wizard picks the cluster for a stack on its own and offers clusters next to hosts for a volume job. A volume job on a cluster takes only volumes a service on that cluster mounts. A job stays on the host or cluster it was created for; to move it, create a new job.

Swarm creates a stack's volume on every node a task of the stack lands on, so one volume can have several copies. Before each run, and in the wizard under **Where the data is**, Dockmesh reads the cluster's services and tasks through a manager and asks the agent of every node for the volume:

- **Shared storage** is backed up once, through a node that runs a task of the service if one has an agent. A volume counts as shared when its driver is not `local`, or when it is `local` with `driver_opts.type` `nfs`, `nfs4`, `cifs` or `smb3`. If the nodes disagree on the driver options, every node's copy is backed up instead, with a warning. For other setups, such as a `local` bind to a share every node mounts, tick **Treat as shared** for that volume.
- **A node-local volume** is backed up on every node that has it, each copy separately. The archive names them `volumes/<volume>@<node id>.tar.gz`, and the run page lists them by node name. A service with tasks on several nodes gets a warning: each node has its own data. Use shared storage or a placement constraint.

Each copy is read through the agent of its node, one after the other, into the same archive; the target credentials stay on the server. A run fails before anything is written when:

- a task of a service that mounts the volume had a container on a node without a Dockmesh agent. The run names the volume and the node, and a notice asks to install the agent there (**Hosts → Add host**, opened with the node's name filled in). The notice closes at the next run of a job on that cluster once the node has an agent.
- the agent of a node that ran such a task can't be reached;
- the volume exists on no node yet: start the services that use it first.

After the archive is written and read back, Dockmesh checks where the tasks run now. A task that moved to a node whose copy is not in the archive (a node failure, drain or update during the run) leaves the run **successful with warnings**, naming the service and both nodes: the archive holds the copy from the old node, and the new node's copy is not in this backup.

A [hook](#hooks) of a cluster job names a service instead of a container. It runs in the service's task on every node whose copy of a node-local volume the run backs up, so each copy gets its own fresh dump; for a service with only shared storage it runs in its first task. A hook of a service scaled to 0 replicas is skipped: the run ends **successful with warnings** and the archive's manifest names the skipped hook. A hook whose service has replicas but no running task, or whose task runs on a node without a Dockmesh agent, fails the run before any hook runs. Saving such hooks needs `containers.exec` on the cluster. Cluster runs restore per volume and node ([Restore a Swarm backup](#restore-a-swarm-backup)). A volume job on a node's own host still backs up only that node's copy and restores as any host job.

Volume backups use a short-lived helper container: `alpine:3.24` on the server's host, `busybox:1.38` on agent hosts, both pinned by digest. Dockmesh pulls the image if it is missing and stops with the registry's error if that fails. On a host without internet access, see [outbound connections](./hardening.md). Archives of agent hosts stream through the server to the target.

#### Stop the services during the backup

A stack job on a cluster can stop the stack's services for each run (**Stop the services during the backup** in the wizard, `stop_services` in the API). Use it when the data must not change while it is read and no dump hook fits, or when you need a strict point in time: with the services down no task can move during the run.

- The run first runs the pre-hooks, then scales every replicated service of the stack that mounts a backed-up volume to 0 and waits until its tasks are gone (up to 5 minutes, else the run fails and the services are scaled back).
- As soon as the volumes are read, before the upload is verified, it scales each service back to the count it had and waits for its tasks. Post-hooks then run in the new tasks.
- The stack stays locked for the whole run: a deploy, scale or restore of the stack in that time is refused as busy. A run that finds the stack busy waits up to 5 minutes for it.
- The audit log records each scale of the stack with `by: backup job <name>, run <id>` in its details.
- A scale-back that fails three times leaves the run **successful with warnings** and raises a notice naming the service and its count, with a link to scale it on the stack page. Dockmesh keeps trying every 30 seconds and closes the notice once the service is back.
- If the server stops during a run with the services down, it scales them back after the next start, as soon as a manager of the cluster answers, and marks the run failed. A service that someone scaled in the meantime, or that was removed or recreated, is left as it is.

Only replicated services can be stopped: saving the option is refused when a global service or a job mounts a backed-up volume (use a dump hook for those). Saving the option, and starting a run of such a job with **Run now**, need **Stacks: Deploy** on the stack, as scaling it by hand does; scheduled runs run as the job. Services already at 0 replicas are left alone.

## Targets

A target is where archives go. Targets are saved objects: create them under **Backups** → **Targets** → **New target**, or set one up in the job wizard, which saves it under the job's name. Several jobs can share one target. Editing a target changes where every job that uses it writes from the next run on; the target page lists those jobs under **Jobs writing here**. A target that jobs still use, or that still holds kept archives of runs, can't be deleted.

| Type | Wizard label | Config fields | Defaults |
|---|---|---|---|
| `local` | **Local directory** | `path` | see below |
| `s3` | **S3 / object store** | `endpoint`, `bucket`, `region`, `access_key`, `secret_key`, `prefix`, `use_ssl`, `ca_cert` | region `us-east-1`, `use_ssl` off; turn it on for anything but a local MinIO, otherwise credentials and data travel unencrypted |
| `sftp` | **SFTP over SSH** | `host`, `port`, `username`, `password`, `private_key`, `path` | port 22, path `/backups` |
| `smb` | **SMB / NAS share** | `host`, `port`, `share`, `username`, `domain`, `password`, `path` | port 445, path `backups` |
| `webdav` | **WebDAV** | `url`, `username`, `password`, `path`, `ca_cert` | path `/backups` |

The target wizard has three steps (**Type**, **Connection**, **Test**). **Run test** connects, authenticates, writes, reads back and deletes a probe file. You can also save without testing; the next run reports any error.

Passwords, S3 secret keys and SFTP private keys are stored encrypted with the server's secrets key and are never shown again after saving. Leave a secret field empty when editing to keep the stored value.

Archives are written to `jobs/<job id>-<job name>/<UTC timestamp>-r<run id>.tar.gz`, with `.age` appended when the run is encrypted. The job name is lowercased and every character other than `a-z`, `0-9` and `-` becomes `-`. Archives that older versions wrote to `jobs/<job name>/` stay where they are and are still restored and pruned from there. A run remembers the target it wrote to and where that target pointed at the time (path, bucket, prefix, share or server, not the credentials). Renaming a job starts a new folder, and older archives stay in the old one. Changing a job's target, or a target's path, bucket, prefix or share, leaves the archives already written where they are: restore, verify, download and retention of those runs use the place they were written to, with the target's current credentials. Saving such a change says how many older backups stay at the old location. Credentials are only used for the server and user they were entered for: after a target moves to another server, URL, endpoint or user, the runs written before can't be read through it (restore and verify say so) until the target points at that server again.

Runs taken before Dockmesh recorded this (before v0.6.0) are looked up on the job's current target and then, by checksum, on every other saved target. The first time such a target is edited or the job is switched after the upgrade, Dockmesh notes the previous location on those runs, so they stay readable. If no saved target has the archive, restore and verify answer that it was not found and name where it most likely is; point the target back there, or move the archives to the new location.

### Target types: local, S3, SFTP, SMB, WebDAV

What to know about each type:

- **Local** writes on the server's disk, also for jobs of agent hosts. A local target may only write below an allowed directory, set in the `backups.local_roots` setting (one absolute path per line). A new install allows `/srv/backups` and `<data directory>/backups`; an upgraded install also allows the paths its local targets already used, and admins get a notice to review them. Changing `backups.local_roots` needs Settings & audit: Manage on everything (see [Setting `backups.local_roots` and `backups.timezone`](#setting-backupslocal_roots-and-backupstimezone)). The wizard suggests `<data directory>/backups`. A local target without a path writes to `<data directory>/backups`, or, on installs upgraded from a version that resolved an empty path against the working directory and already had archives there, to that old `./data/backups` directory; the choice is stored in `backups.empty_path_dir`. A relative path is resolved against the server's working directory (`/` for the systemd service), so use absolute paths. A local target on the server's own disk does not protect you against losing that disk.
- **S3**: works with AWS S3 and S3-compatible stores. Don't start the prefix with `/`; trailing slashes are removed. **Use TLS** is off by default, so the target talks plain HTTP to the endpoint unless you tick it. Archives stream to the bucket without a temporary file.
- **SFTP** takes a password, a private key (PEM or OpenSSH) or both. The server's host key is recorded on the first connection. If it changes later, runs to that target fail, admins get a notice, and the job and target menus offer **Accept new host key…**. Accept it only if you know why the key changed. A relative path starts at the login directory.
- **SMB** connects directly from the server process; nothing is mounted on the host. The path is relative to the share; don't start it with `/`.
- **WebDAV** writes each archive to `backup-spool/` in the server's data directory and uploads it when the run finishes, so the data directory needs free space as large as the archive plus 250 MB. If the space runs out, the run fails with a message.

A run whose transfer stops moving data, because the target no longer answers or the source host stops sending, fails after 10 minutes without progress with "target stalled", and the job can run again. Slow transfers that keep moving are not cut off.

### Setting `backups.local_roots` and `backups.timezone`

Neither setting has a field in the UI. Set them through `PUT /api/v1/settings`, which takes a list of key/value pairs:

```bash
curl -s -X PUT -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" \
  -d '[{"key":"backups.local_roots","value":"/srv/backups\n/mnt/nas/dockmesh"},
       {"key":"backups.timezone","value":"Europe/Berlin"}]' \
  https://dockmesh.example.com/api/v1/settings
```

The endpoint needs Settings & audit: Manage on everything; `backups.local_roots` and `backups.empty_path_dir` also need `system.upgrade`, so a custom role with only `system.update` gets `403` for them. A time zone that is not a valid IANA name is rejected. A new directory must be an absolute path outside system directories (`/etc`, `/usr`, `/proc`, `/run`, `/root` and the like) and must not contain the data directory; other values are refused when saved. The service unit only lets the service write to the directories it knew when it was written. On an install with the root updater (every install from this version on), the Backups page lists the directories the service can't write to yet and offers **Allow writing**: after you confirm, Dockmesh waits for running deploys and updates, then the root updater writes the unit again from the stored settings and restarts the service for a few seconds (`POST /api/v1/system/unit-rewrite`, needs `system.upgrade`). If the server doesn't come back with the new unit within 180 s, the old unit is restored and admins get a notice. Without the root updater, run `sudo dockmesh system write-unit` and `sudo systemctl restart dockmesh` yourself. A directory that doesn't exist yet and can't be created by the service is listed with the command to create it.

## Creating a job

Click **New backup job** on the **Jobs** tab. The wizard has four steps:

1. **Source**: **Job name** and what to back up, with the host as described above.
2. **Schedule**: **Frequency** is hourly, every 6 hours, daily, weekly, or a raw 5-field cron expression. The default is daily at 03:00.
3. **Target**: **Write to target** picks a saved target or sets up a new one. The same step holds the encryption switch (**Encrypt at rest with age**, on by default).
4. **Retention**: how many archives to keep, and the pre- and post-backup hooks.

Job names must be unique after the normalisation above; `dockmesh-system` is reserved for jobs with a system source.

### Schedules and time zone

Schedules run in the time zone set in `backups.timezone`, an IANA name such as `Europe/Berlin`. Without it they use the time zone of the `dockmesh` process (for the systemd service, the host's `/etc/localtime`). Cron expressions have five fields; day of week is 0–6 with Sunday as 0 (`7` is rejected), and names (`MON`, `JAN`) and `@daily`/`@hourly` are accepted. Daylight-saving changes are handled like classic cron. A schedule with a fixed time (no `*` in the minute or hour field, such as `30 2 * * *` or `@daily`) runs once on both change nights: when the clock goes back, a time in the repeated hour runs at its first occurrence only (`30 2 * * *` runs at 02:30 summer time, not again at 02:30 winter time); when the clock goes forward, a time in the skipped hour runs when that hour ends (03:00 in Europe). A schedule with `*` in the minute or hour field (`*/15 * * * *`, `0 * * * *`, `@hourly`) follows the clock: it runs in both passes of the repeated hour, and times in the skipped hour don't run. An hour field that lists hours (`0 0-23 * * *`, `0 1,2,3 * * *`) counts as a fixed time. The **Backup overdue** alert uses the same rule for the length of an interval. The schedule step shows the zone in use. Changing the setting takes effect at once; runs in progress continue.

A job that is still running is not started a second time: a scheduled run is skipped with a notification, and **Run now** answers that the job is already running.

### Retention

Retention runs after each successful run and has two settings, **Keep the newest N runs** (`retention_count`) and **Max age (days)** (`retention_days`). 0 turns a rule off. Both rules are applied independently: an archive is deleted if it is not among the newest N, or if it is older than the maximum age, even when it is among the newest N. The newest archive is never deleted.

Retention works from the job's own run records, not from a listing of the target, so it never touches files of other jobs. It deletes each archive where its run wrote it, also after the target or the job's target changed; while that place can't be opened (an SFTP server without a recorded host key) the run stays listed and is retried. Only successful runs count. A failed run deletes its partial archive right away; if that fails, the next retention pass retries. Runs whose archive retention removed stay in the list as pruned and can no longer be restored. Deleting a job keeps its runs and archives.

### Missing archives

A run shows **archive missing** when its target answered but the archive was no longer there, for example because it was moved or deleted outside Dockmesh. Restore, verify, download and retention notice this; an unreachable target doesn't count. The run can't be restored or downloaded (the API answers 409 `archive_missing`), and retention no longer counts it as one of the newest runs. Open the run to see where Dockmesh looked. Put the file back and click **Check again**, or click **Remove from list…** (Backups: Manage), which deletes only the run and its log.

### Encryption

With **Encrypt at rest with age** on, the archive is encrypted to the server's age key (`secrets.age-key` in the data directory), the same key that protects stack `.env` files and stored credentials. There is no per-job key or passphrase.

Encryption needs secrets encryption on the server (`DOCKMESH_SECRETS_ENCRYPT_ENV`, on by default). With it off, a job set to encrypt can't be saved as enabled or be enabled, and an existing one fails its runs instead of writing an unencrypted archive; admins get a notice listing those jobs.

Keep a copy of the key outside the server: without it nobody can decrypt the archives, Dockmesh included. **Download key backup** under **Settings** → **Encryption key** saves it; see [Disaster recovery](./disaster-recovery.md#export-the-age-key). **Rotate key…** on the same page creates a new key and re-encrypts everything the server stores encrypted, except the archives. Earlier keys are kept in `secrets.age-key.history` and included in the downloaded key file, so archives from before a rotation can still be restored. Download the key again after every rotation.

## Hooks

A hook is a command that Dockmesh runs with `docker exec` in a named container on the job's host. Pre-backup hooks run before the archive is written, post-backup hooks after it. On a cluster job a hook names a service and runs in its tasks ([Swarm clusters](#swarm-clusters)).

| Rule | Behaviour |
|---|---|
| Timeout | 5 minutes per hook |
| Output | Up to 16 KB per hook goes into the run log |
| Pre-hook fails | The run fails before anything is written |
| Post-hook fails | The run is "completed with warnings"; the archive is complete and can be restored |
| Post-hooks after a failure | They run when at least one pre-hook ran, also if a later pre-hook, the archive or the upload failed, so a service a pre-hook stopped comes back |
| Container | Must exist on the job's host when the job is saved |

The last step of the wizard lists the hooks as rows of container and command. The container field suggests the containers of the picked stack, or those that mount the picked volume. The wizard runs each command with `sh -c`, so redirects and the container's environment variables work. A hook saved through the API keeps its exact `cmd` as long as its row isn't edited.

The presets (**PostgreSQL dump**, **MySQL dump**, **MariaDB dump**, **Redis save**, **MongoDB dump**) add a row with a command for the official images. The dump presets write into the image's data directory (for example `/var/lib/mysql/dockmesh-dump.sql`), which is the volume a stack backup includes. Pick the container, and change the path if your container keeps its data elsewhere.

Hooks run commands inside containers, so saving a job with hooks needs the Terminal extra (**Open a terminal in containers**) on each hook container's host or stack. Hooks into Dockmesh's own containers (the server, the reverse proxy, agents and helpers) can only be saved by an admin. A hook in another container that mounts one of [Dockmesh's own volumes](../features/volumes.md) runs only if an admin saved the job; otherwise the run fails and a notice says so.

Through the API, `cmd` is an argv list. Use `["sh", "-c", "..."]` when the command needs a shell:

```bash
DM=https://dockmesh.example.com/api/v1
TOKEN=dmt_xxxxxxxx
JOB=7
curl -s -H "Authorization: Bearer $TOKEN" "$DM/backups/jobs/$JOB" \
| jq '{name, host_id, target_id, sources, schedule,
       retention_count, retention_days, encrypt, enabled, post_hooks,
       pre_hooks: [{container: "analytics-db-1",
                    cmd: ["sh", "-c", "pg_dumpall -U postgres > /var/lib/postgresql/data/all.sql"]}]}' \
| curl -s -X PUT -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" \
       --data @- "$DM/backups/jobs/$JOB"
```

## Default system backup

`PUT /api/v1/backups/system/enabled` with `{"enabled": true}` creates a job named `dockmesh-system`: system source, daily at `0 3 * * *`, 14 days retention, local target `<data directory>/backups`, encrypted when secrets encryption is on. If a job with a system source already exists, it is enabled instead. `{"enabled": false}` disables it. The endpoint is admin-only and the UI has no switch for it; you can create the same job in the wizard with **Whole dockmesh**. Point it at an off-host target, for the reasons given under [Targets](#targets).

Installs upgraded from versions that created this job on their own flag it for review on the **Jobs** tab with **Keep** and **Disable** buttons. The job keeps running on its schedule until someone chooses.

## Running and monitoring

**Run now** (in a job's row menu and on the job page) and **Run all enabled** in the page header start runs in the background, so closing the page does not stop them. Each run shows its steps and live log in the progress dialog; the running-operations indicator in the top bar opens it from any page. The steps are: connect to host and target, pre-backup hooks, archive and upload, read back and verify, post-backup hooks, retention. After the upload the archive is read back from the target and its SHA-256 compared with what was written.

The **Runs** tab lists every run with its status, size and duration; open one for its log and details. A failed run, or one that completed with warnings, sends a bell notification to users who may view backups on the job's host (system jobs: users with Settings & audit: Manage on everything); without a notification channel on the alert rules, the bell is the only signal. A run of a job whose host is offline or gone fails. Successful runs don't; they are listed under **Activity**. A run that was still running when the server stopped is marked failed at the next start.

From the command line, `dmctl backup run <job>` starts a run, waits until it finishes and exits non-zero when it failed; `--no-wait` returns once it started. See [dmctl](../reference/dmctl.md).

The server exports `dockmesh_backup_last_run_timestamp_seconds` and `dockmesh_backup_last_duration_seconds` per job (label `job`) for the most recent successful run; see [Monitoring](../features/monitoring.md#prometheus-metrics). The built-in alert rules for failed and overdue backups are described in [Alerts](../features/alerts.md).

### Cancelling a run

**Cancel** in the progress dialog and in the job and run lists stops a run in any step. It needs the same permission as starting it. A hook that is running finishes first, since Docker can't stop a command inside a container. Post-backup hooks still run, and the unfinished archive is deleted from the target (if that fails, the next run of the job retries). The run is recorded as failed with "cancelled by a user", and its operation as cancelled, naming the step it stopped in. A cancel during the post-backup hooks comes too late: the archive is already complete and the run succeeds.

## Restore

Click **Restore…** in a run's row menu or on the run's page, or **Restore last run…** in a job's menu. The dialog asks for:

- **Volume name** or **Stack name**: where to restore. It defaults to a copy named `<source>-restored`; enter the source name to restore over the original. A volume is created if it doesn't exist.
- **Host**: defaults to the host the backup was taken on, marked "(backed up here)". You can pick another host you may restore on.
- **Existing data**: **Replace** (the default) or **Merge**.
- The target name, typed to confirm.

**Merge** writes the archive's files over what is there and keeps everything else. **Replace** makes the volume match the backup: it extracts the archive into a staging directory inside the volume and swaps the old contents out only after it extracted completely, so a broken connection to the agent, a failing extraction or too little free space leaves the volume as it was. Replace needs free space for the old and new contents side by side, a run with a recorded checksum, an up-to-date agent on agent hosts, and no running container using the volume. Dockmesh does not stop containers for you: stop the stack first and deploy it afterwards.

Every restore downloads the archive once, checks it against the recorded checksum, verifies it completely and restores from that same copy, so a damaged or swapped archive never overwrites anything. The copy goes to `backup-spool/` in the server's data directory; the restore is refused before the download when the archive's recorded size doesn't fit there with 250 MB to spare. Only one restore at a time may write a given volume or stack, and at most two restores run at once. A restore shows its steps in the progress dialog and can be cancelled while it downloads or verifies the archive; nothing has been written then. Once it writes, it runs to the end.

A few old runs have no recorded checksum. Dockmesh then can't tell whether the archive was changed or damaged since it was written, so the dialog says so and asks you to confirm, and only **Merge** is possible. In the API, set `accept_unverified`; without it the answer is 409 `backup_unverified`. Failed runs can't be restored.

- **Volume run**: restored into the named volume on the chosen host.
- **Stack run**: the stack files are written to the stack directory on the server and the volumes go to the chosen host. Restoring under another stack name gives the copy its own volumes (`<new-stack>_<volume>`); volumes with a fixed `name:` are left alone and listed as warnings. The stack is not redeployed; deploy it afterwards. The stack page of a stack whose `compose.yaml` is missing offers **Restore from last backup**, which restores its newest stack run in place with **Replace**, or with **Merge** when that run has no recorded checksum.
- **System run**: see [Restoring the whole system](#restoring-the-whole-system).

### Restore a Swarm backup

A run of a cluster job lists every volume with its copies. For each volume pick the **copy** to restore (one per node for a node-local volume) and the **node** it goes to; only nodes with a Dockmesh agent are offered. Dockmesh suggests:

- the copy: the one from the node a service of the volume is pinned to (`node.hostname == …` or `node.id == …`), else the only copy. With copies from several nodes and no pinned service you pick it yourself.
- the node: the pinned node, else the node a task of the service runs on, else the node the copy came from.

A node-local volume that doesn't exist on the node yet is created there with the stack's namespace label, so Swarm uses it when a task lands on that node. A network volume (NFS, CIFS or a volume plugin) has to exist on the picked node already; its data is restored once. A node-local volume with driver options (a bind to a node path) has to exist on the node too.

Dockmesh doesn't stop or scale services for a restore. While a running task of a service sees the volume (on the picked node, or anywhere for a network volume), the volume is marked **in use** with a link to scale that service to 0, and the restore is refused with `409` (`volume_in_use`), in both modes. Scale the service back up afterwards. If the restore brought back a config file that changed since the backup, the scale first asks to confirm it as changed outside Dockmesh; confirm it, or deploy the stack. When the service isn't pinned to the node you restored to, the dialog warns that it may start on another node and see an empty volume, and shows the constraint that pins it, for example `deploy.placement.constraints: [node.hostname == m2]`. Dockmesh doesn't change the compose file for you.

Stack files go to the stack directory on the server, as for host stacks. Restoring under another name works if that stack is not deployed or runs on the same cluster. While a restore runs, the stacks of its volumes can't be deployed or scaled on the cluster. In the API, `POST /api/v1/backups/runs/{id}/restore-plan` shows the same choices, defaults and checks without writing anything, and `volumes` in the restore request picks copy and node per volume.

Restoring into one of Dockmesh's own volumes (the proxy and agent volumes, or any volume a server, proxy or agent container mounts) is refused for non-admins.

The run page also offers **Download archive**, which streams the archive decrypted, as plain `.tar.gz`.

### Restoring the whole system

**Restore system…** on a system run, or **Restore system from file…** on the **Runs** tab for an uploaded `.tar.gz` or `.tar.gz.age`, opens **Restore the whole system**. For an encrypted archive of another install, add the backup key file exported there. **Check backup** unpacks the archive next to the live files and runs the restore checks; nothing is replaced yet. **Restart and restore** then restarts Dockmesh, which swaps the restored files in before it opens the database. Volumes and running containers are not touched. Sign in again with an account of the restored install.

The replaced files are kept in `<data>/.pre-restore/<time>` and `<stacks>.pre-restore-<time>`. They include the old database and secret key, so the **Backups** page shows them to admins with a **Delete** button; remove them once the restored install works.

System restores need Settings & audit: Manage on everything. Restoring onto a fresh install and from the command line is covered in [Disaster recovery](./disaster-recovery.md#rebuild-a-server).

## Verify

Apart from **Check again** on a run with a missing archive, verification has no UI. Both endpoints need the **Operate** level for backups (`backups.restore`):

| Endpoint | What it checks |
|---|---|
| `POST /api/v1/backups/runs/{id}/verify` | Stack and volume runs: walks the archive (decrypting encrypted runs), checks that every volume of a stack is present, and compares the SHA-256 of the stored file with the recorded one. System runs (admins only): extracts to a temporary directory, opens and migrates the database, checks for an admin user and warns on a missing CA certificate or key, audit genesis or `secrets.env`. |
| `POST /api/v1/restore/verify` | An uploaded, unencrypted system archive (multipart field `file`), with the same checks as a system run. |

## Permissions

Backup permissions come from the **Backups** area of a role, on assignments that cover the job's host (everything, a host or a host tag). An assignment on a single stack covers a cluster job that backs up exactly that stack, with its runs. Host jobs of that stack are listed for it, but running, changing and restoring them needs an assignment that covers the host. It reaches no volume job and no job of another stack.

| Backups level or extra | Allows |
|---|---|
| View | List jobs, targets and runs and read run logs on covered hosts |
| Operate | Run jobs now, restore and verify runs |
| Manage | Create, edit and delete jobs and targets, remove runs whose archive is missing |
| Extra **Download backup archives** | Download decrypted archives of covered hosts; stack archives contain the stack's secrets |
| Extra **Export the backup encryption key** | Download the key that decrypts every backup; needs an assignment on everything |

Further rules:

- **Backups: Manage gives access to everything in the backups**, also without the **Download backup archives** extra. Whoever creates or edits a job chooses its target and whether the archive is encrypted, so they can have any stack or volume on the hosts and clusters they cover written to a place they can read. That includes volume data and every file in the stack folder, such as `compose.yaml` or an `app.env`. An environment saved in Dockmesh with secrets encryption on (the default) is in the archive only as the encrypted `.env.age`. A `.env` that is stored unencrypted is readable: one saved with `DOCKMESH_SECRETS_ENCRYPT_ENV=false`, or one put into the folder by hand, as long as the environment has not been saved in Dockmesh since. Give this level only to people who may see that data.
- The host of a run is the one it was taken on, even if its job was moved later; viewing and restoring a run, and where a restore goes by default, follow that host. Restoring onto another host needs that host in scope too.
- Restoring a stack run writes the stack's compose file and environment, so it also needs **Deploy** on that stack (**Manage** to create a new one), on the restore host and on the host the stack is deployed on.
- Restoring a stack run under another stack name also needs the right to read the environment of the stack in the backup, on the host or cluster the run was taken on: **Deploy** on that stack or the **See environment values** extra. The copy contains that environment, so everyone who may read the copy's environment sees the original's.
- A cluster job and its runs need the Backups level on the cluster (a `cluster` assignment, or one on everything), narrowed to the stack for a stack job: a role on that stack covers it too. A role on a host that is a node of the cluster does not reach them, also not for that node's copy. **Where the data is** needs View there and lists only the volumes of the job's source. Restoring a cluster run needs Operate there; its stack files also need **Deploy** on the stack on the cluster (**Manage** to create a new one).
- Testing, editing or deleting a saved target needs access to every job that uses it.
- System backup jobs, their runs and their targets are admin-only (Settings & audit: Manage on everything), as is the target the audit log is archived to. Jobs and runs that back up Dockmesh's own volumes are admin-only too, since those volumes hold the proxy's TLS keys.

See [Permissions](../concepts/permissions.md).
