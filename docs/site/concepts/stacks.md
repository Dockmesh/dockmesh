---
title: Stacks
description: How Dockmesh stores stacks as Compose files on disk, what it keeps in the database, and exactly what a deploy does with your compose.yaml.
---

A stack is one Compose project: a directory under the stacks root with a `compose.yaml` in it. The directory name is the stack name and the Compose project name, so every container Dockmesh creates for the stack carries the label `com.docker.compose.project=<name>`. Labels starting with `com.docker.compose.` or `dockmesh.` are reserved, and a deploy refuses a compose file that sets one. Exceptions are the [`dockmesh.tunnel` labels](../features/reverse-proxy.md) of a service, and `com.docker.compose.project` and `com.docker.compose.service` with the value the container gets anyway.

## The filesystem is the source of truth

Each stack lives in its own directory under `DOCKMESH_STACKS_ROOT` (default `./stacks`; `install.sh` sets `/var/lib/dockmesh/stacks`). There is no per-host subdirectory; which host a stack runs on is recorded in the database.

| File | Purpose |
|---|---|
| `compose.yaml` | The Compose definition. Required. |
| `.env.age` | The stack's environment variables, encrypted with the server's age key. Used when secrets encryption is on (`DOCKMESH_SECRETS_ENCRYPT_ENV`, default `true`). |
| `.env` | The same variables in plaintext (mode `0600`). Used when secrets encryption is off. |
| `compose.<env>.yaml` | Optional environment override files, for example `compose.prod.yaml`. |
| `.dockmesh.meta.json` | Dockmesh's per-stack settings: the default environment override and auto-scaling rules. |

Only one of `.env` and `.env.age` exists at a time; saving the environment in the UI writes one and removes the other. When both are present, `.env.age` wins, so a hand-written `.env` next to an existing `.env.age` is ignored. If `.env.age` exists but encryption is turned off, reading the stack fails.

Keep `secrets.age-key` in the data directory backed up. Without it, every `.env.age` is unreadable.

The encryption covers the stack's `.env` at rest in the stacks directory. Plaintext copies of the environment still exist in other places: in the temporary staging directory during a deploy (mode `0600`, removed afterwards), and in the container configuration Docker keeps on the host (`docker inspect` shows it). Agents keep only `compose.yaml` and `.dockmesh.meta.json` of a stack; a `.env` copy left by an agent before 0.6.0 is removed at the next deploy of that stack, unless a container of the stack bind-mounts it or its directory. Template placeholders used in `compose.yaml`, generated secrets included, are written into `compose.yaml` in plain text.

The full directory tree is in [Filesystem layout](../reference/filesystem-layout.md).

### Stack names

Names must be 2 to 63 characters, match `^[a-z0-9][a-z0-9-]*[a-z0-9]$` (lowercase letters, digits and hyphens, no leading or trailing hyphen), and must not be one of the reserved names `dockmesh`, `agent`, `system`, `api`, `admin` or `config`. Directories under the stacks root that break these rules, or that have no `compose.yaml`, are ignored.

### Editing files outside Dockmesh

You can edit stack files with any editor, `git pull` or `rsync`. Dockmesh notices such changes in three ways:

- **While a stack page is open**, a watcher on the stacks root and each stack directory reports changes to `compose.yaml`, `.env` and `.dockmesh.meta.json` as a banner ("… was modified outside Dockmesh") with **Reload** and **Ignore**. Dockmesh's own writes are not reported.
- **Before anything is built from the stack files**, Dockmesh compares `compose.yaml`, `.env`, `.env.age`, `.dockmesh.meta.json` and every `compose.<env>.yaml` override file with the checksums it recorded when it last wrote them. A new or deleted override file counts as a change too. The checksums are kept in the database, so a container that can write the stack directory can't update them. Changed files are listed on the stack page ("Modified outside Dockmesh: …"), and a deploy, rollback, migration, scale, rolling update or image update of a stack container asks for confirmation first (**Deploy anyway**). A git auto-deploy can't ask, so it is held back and the stack's deployers get a notice to review and deploy by hand. The auto-scaler can't ask either: it leaves the stack alone and raises a notice until the files are confirmed.
- **On every save from the editor**, Dockmesh sends the version of `compose.yaml` and `.env` the editor loaded. If either file changed on disk in the meantime, nothing is written and a dialog shows the difference between your version and the one on disk. **Use the version on disk** drops your edits and reloads, **Save mine anyway** overwrites the file and is recorded in the audit log, and **Cancel** goes back to the editor with your edits intact.

Nothing is redeployed automatically. The next deploy picks up whatever is on disk.

A service with a writable bind mount of the stack directory (`.:/app`), of a directory above it (`..`, `/srv`, `/`), of the same directory through an absolute path or a symlink, or of `compose.yaml`, an override, `.env` or the meta file, can rewrite the files its next deploy uses. The stack page names each such service and mount, and **Deploy** asks before it goes ahead; the deploy itself is not refused. Mount a subdirectory such as `./data`, or add `:ro`. Sources written with variables are not checked.

A stack directory you create by hand while the server is running does not appear in the stack list until the server restarts. To bring in existing Compose projects, use `dockmesh import compose-dir` or adopt a running project from the UI (see [Stacks](../features/stacks.md)).

## What the database holds

- **Deployment record:** one row per stack name with the host ID and a status (`deployed` or `stopped`). A stack that was never deployed has no record and shows as **Not deployed**; until its first deploy it belongs to the host it was created for.
- **Deploy history:** for each deploy the base `compose.yaml`, the name of the environment override it used, and the image tag each service ran. Rollback redeploys one of these entries. The `.env` is not stored.
- **File checksums** of `compose.yaml`, `.env`, `.env.age`, `.dockmesh.meta.json` and the `compose.<env>.yaml` override files as Dockmesh last wrote them.
- **Dependencies** between stacks, **git-source** bindings, **templates** and **global environment variables**.

### One host per stack

The deployment record is keyed by stack name, so a stack is deployed on exactly one host, or on one [Docker Swarm cluster](../features/swarm.md). If you deploy the same stack to a second host, the record now points at the second host and the containers on the first host keep running unmanaged. To run the same app on two hosts, create two stacks (`app-eu`, `app-us`).

The stack page deploys to the host selected in the host switcher. With **All hosts** selected it uses the host from the deployment record, or the host the stack was created for.

### Stacks without a recorded host

Since 0.6.2 Dockmesh has no host to deploy a stack without a recorded host to: Git auto-deploys fail and image updates are refused until someone deploys it once by hand. Before 0.6.2 such a stack counted as the server's. Stacks adopted on an agent before 0.6.2 and not deployed since are the usual case.

When 0.7.0 or newer starts the first time, it lists the stacks that have no recorded host at that moment and looks for their containers on the server and on every agent. Only containers that Dockmesh deployed count, the ones labelled `dockmesh.managed=true` with the stack's name as compose project. A project of the same name started with the docker CLI does not count.

- **On exactly one host, and the stack's last successful deploy in its deploy history was on that host:** that host is recorded for the stack. The audit log has an entry `stack.host_recorded`, and admins get a notice naming the stack and the host.
- **Anything else** (several hosts, none, or last deployed elsewhere): nothing changes; deploy the stack once by hand on the host it belongs to. Labels can be set by anyone who controls a host's Docker daemon, so the server's own deploy history decides. Adopted stacks that Dockmesh never deployed have neither the label nor a history entry and stay in this group. A stack deleted or created again after the upgrade is a new stack and is left out.

Dockmesh records a host only once every host was listed. While an agent is offline it waits and looks again when an agent connects, and every five minutes. A stack that gets a host in the meantime keeps it. Stacks created after the first successful start of the new version are never part of this.

Admins get one notice, **Stacks without a host**, that lists every stack in the **Anything else** group with the reason: its containers run on several hosts, on none, on a host Dockmesh did not deploy it to last, or a host could not be listed (shown once Dockmesh has waited five minutes; it keeps looking).

On the **Stacks** page the filter **Without a host** shows the same stacks, each with **Deploy once**: pick the host and the stack is deployed there like any other deploy, which needs `stacks.deploy` on that host. `dmctl stacks hostless` prints the same list. Once a stack is deployed or a host is chosen for it, it leaves the list for good; the notice closes when the list is empty.

## How a deploy reconciles

Before a deploy, Dockmesh puts the global environment variables in front of the stack's `.env` (a key in the stack's `.env` wins) and, when an [environment override](#environment-overrides) is active, merges it into `compose.yaml`. The deploy itself runs the same steps on the server's host or inside the agent:

1. Write `compose.yaml` and the environment into a temporary staging directory and parse them with the Compose library (compose-go). The environment is used for `${VAR}` interpolation.
2. Check the start order and the `depends_on` conditions. A file that can't be deployed as written is refused here, before anything changes.
3. Pull images for all services. An image is pulled when it is missing locally, when the service sets `pull_policy: always`, or when a git auto-deploy forces it. If a pull fails for an image that is not cached, the deploy stops here and the running containers are not touched.
4. Hand over to the host's [compose engine](#compose-engine), which creates missing networks and volumes and replaces containers, dependencies first. A new container is created before the old one is stopped; if Docker refuses to create it, the old container keeps running.
5. Wait for the new containers to become healthy.

### Compose engine

Each host deploys with one of two engines. Choose it on the host's page, **Maintenance** tab, with the **Hosts: Manage** level on that host:

| | Compose | Classic |
|---|---|---|
| What it is | The library behind `docker compose` | Dockmesh's earlier engine |
| Default for | Installations that start with 0.7.0 or newer | Installations upgraded from an earlier version |
| Compose fields | All that `docker compose` applies, except [the refused ones](#compose-fields-the-compose-engine-refuses) | [These](#compose-fields-that-are-honoured); the others are [ignored](#compose-fields-that-are-ignored) |
| A deploy replaces | Containers of services that changed | Every container |
| **Stop** removes | Containers and the stack's networks | Containers |
| Networks whose definition changed | Created again | Left alone |

Classic will be removed in 0.8.0. An agent older than 0.7.0 always uses Classic; the host page says so until you upgrade it. [Switch to the Compose engine](../operations/compose-engine.md) explains how to check a host before switching, the switch itself and the way back.

**Switching to Compose.** Nothing happens to running containers until a stack's next deploy. That deploy replaces each container once; names, networks, volumes and the number of replicas stay. Until then the stack page says **Not adopted by the Compose engine yet**. Two things to know before you deploy:

- Settings that had no effect so far start to apply, for example memory limits, `security_opt`, `devices` or `logging`. The stack page lists them while the host is still on Classic. After the switch, **Deploy** and **Roll back** list them again and ask before anything changes (the API answers `409` with `code: settings_now_apply` until the request sends back that answer's `settings_token` as `settings_confirmed`; a different list asks again). A git auto-deploy goes ahead and raises a notice with the list for everyone who may deploy the stack.
- The number of containers each service runs stays as it is; see [Scaling](../features/scaling.md).
- A network that Classic created keeps its settings. To apply new ones, such as an `ipam` section, stop the stack and deploy it again. The deploy says so in a warning.

You can switch back at any time. The next deploy then replaces every container, as Classic always does.

**Several replicas** are replaced one by one, each once the one before is healthy, so a broken version stops at the first. The others keep running the old one. When the definition of a network they use changed, they are replaced at once, because the network has to be created again.

**Deploy and recreate all containers** in the stack's menu also replaces containers whose service didn't change.

**When a deploy fails** or is cancelled halfway, containers that were only stopped are started again, and a half-finished replacement is undone or completed. With Compose, services are replaced side by side where their dependencies allow it. When one fails, some others may run the new version already and others still the old one. Fix the cause and deploy again.

On a Compose host, on the server and on agents, a deploy runs `pre_start` and `post_start` hooks. Dockmesh pulls their images with the registry credentials, like the service images. Secrets and configs without a `file:` (`environment:`, `content:`) reach every replica, including those a later scale adds; a scale pulls a missing service or hook image with the credentials too. As with docker compose, such a secret is copied into the container and readable by every user in it unless you set `mode:` (for example `0400`) and `uid:`. `environment:` takes the value from the stack's environment, never from Dockmesh's own. A hook can be given the same rights as any service (`privileged:`, bind mounts, host network), whatever its service has, so review hooks like services. An image update, and a **stop-first** rolling update with **pause** or **rollback** on failure (the dialog's default is stop-first with pause), replace such a service replica by replica with its hooks run and its secrets and configs copied in, as a deploy does. A **start-first** or **continue** rolling update of such a service is refused on a Compose host.

The output of a failing hook or healthcheck appears in the deploy, scale or update error. In it, Dockmesh replaces the values of the stack's environment, and of secrets and configs without a `file:`, by `********`. Values under 4 characters, `true` and `false`, and the stack's name, service names and ports stay readable. The content of a secret or config with a `file:` is not masked, nor is the previous value of a secret or config you changed, so don't print them from a hook or healthcheck.

The new container gets the named volumes of `compose.yaml` and keeps the old container's anonymous volumes: a path under `volumes:` without a name, or a `VOLUME` of the image. **Stop** removes the containers, so the next deploy starts with empty anonymous volumes; give data that matters a named volume. Before 0.6.2 every redeploy started with empty anonymous volumes; the earlier data may still be in an unused volume, see [Data from before 0.6.2](../features/volumes.md#data-from-before-062).

**Interrupted redeploys.** If the server, the agent or Docker stops while a deploy replaces a container, Dockmesh cleans up when it is back, at the latest before the stack's next deploy, scale or rolling update. If the old container is still there, it stays and is restarted if it was running; otherwise the new one takes over. Both use the same anonymous volumes. Admins get a notice, and the audit log has an entry `stack.redeploy_resolved`. A deploy, stop or scale of the stack waits up to a minute for this, then answers that the stack is busy. Services the deploy had not reached still run the old version, so deploy the stack again. On an agent host this needs agent 0.6.2 or newer.

Containers are named `container_name` if set, otherwise `<stack>-<service>-1`. Networks and volumes without an explicit `name` become `<stack>_<key>`.

**Health gate.** With Compose, only containers the deploy started and services with a healthcheck in the compose file are waited for. If the service has a `healthcheck`, Dockmesh waits up to `start_period + interval × retries + 10s` (retries defaults to 3; 70 s if neither is set) for `healthy`. Without a healthcheck it waits 5 seconds and fails only if the container exited with a non-zero code. A failed health gate fails the deploy, and there is no automatic rollback. With Classic, the deploy stops at that service and later ones still run the old version.

**Removed services.** Services you delete from `compose.yaml` are not removed; their containers keep running. Remove them by hand.

**Stop** removes all of the stack's containers, dependents before what they depend on. Volumes stay, and with Classic the networks too. Containers deployed before 0.6.1 don't record their dependencies and are removed in no particular order.

### Deploys that didn't finish

A deploy, scale, rolling update or image update replaces a stack's containers one service, and for scaled services one replica, at a time. Each of them is recorded from its start until it succeeds. If it fails halfway, the agent's connection drops, or the server is restarted while it runs, the stack page shows **The last deploy didn't finish: n of m containers replaced**, with the error if there was one. The count is the stack's containers created since that operation started.

Containers the operation was replacing at the moment of a crash are finished or put back when the server starts again, so each container is either the old or the new one. The stack as a whole can still run some old and some new containers. One action brings it to one state:

- **Finish** deploys the stack's current files, like **Deploy**.
- **Roll back** deploys the last successful deploy before the unfinished one again, from the deploy history (shown when there is one).

Both need `stacks.deploy`. The notice goes away after the next successful deploy of the stack on that host, or when the stack is stopped. A successful scale, rolling or image update clears only its own record, because it leaves the rest of the stack as it was. Rolling and image updates only run on the server's own host, so only deploys and scales are recorded on agent hosts. Users who may only view the stack see that the operation failed, not its error text. `GET /api/v1/stacks/{name}/unfinished?host=<id>` returns the same information.

### Start order and depends_on

`depends_on` works as in `docker compose`, in the short form (`depends_on: [db]`) and the long one:

| Setting | Effect |
|---|---|
| `condition: service_started` | The dependency is started first. This is what the short form means. |
| `condition: service_healthy` | Waits until the healthcheck passes, for as long as the health gate above. The healthcheck can come from the image. Without any healthcheck the deploy is refused, or goes on with a warning when the dependency has `required: false`. |
| `condition: service_completed_successfully` | Waits until the container has finished with exit code 0, for at most 10 minutes. Any other exit code fails the deploy at that service. A dependency with `restart: always` or `unless-stopped` never finishes and is refused. |
| `required: false` | When the dependency fails or isn't deployed, the deploy goes on and names it in a warning. |
| `restart: true` | When a rolling update or an image update replaces the dependency, this service is restarted afterwards. |

A dependency circle or a dependency on a service that doesn't exist is refused before anything changes.

Scaling up, rolling updates and image updates of a single service check its dependencies the same way, but don't start them: when one is missing, unhealthy or ended with an error, the action is refused, or only warns when it has `required: false`. A container that finished with exit code 0 is fine unless `service_healthy` is asked for. Start the dependency or deploy the stack. A one-off container that was pruned since the last deploy does not block the action; the log says that its result is unknown.

Starting, stopping or restarting a single container from the container list acts on that container only. An agent older than 0.6.1 still starts services in alphabetical order; the deploy says so in a warning.

### Sharing another container's network

`network_mode: service:<name>` puts a service into the network of another service of the stack, for example behind a VPN container. That service starts first. When it is replaced by a rolling update, an image update or a scale, Dockmesh recreates the containers that share its network with the configuration they already run. `network_mode: container:<name>` joins any container on the host by name; Dockmesh doesn't recreate the service when that container is replaced.

A service with either form can't have `ports`, `networks` or `hostname`; the deploy is refused. Publish the ports on the service that owns the network.

Restarting the container that owns the network on its own, outside a deploy or update, cuts off the containers that share it, as with plain Docker. Restart those too, or deploy the stack.

### Compose fields that are honoured

This table and the next one are about hosts with the Classic engine. The Compose engine applies every field that `docker compose` does, apart from the refused ones below, the fields that only work on a Swarm, `jobs`, and values of `pull_policy` other than `always` and `missing`. `COMPOSE_PROFILES` in the stack's environment activates profiles there. The number of replicas in the file counts for a service that has no containers yet; after that, use **Scale**.

| Area | Fields |
|---|---|
| Service | `image`, `container_name`, `command`, `entrypoint`, `environment` (including values loaded through `env_file`), `labels`, `user`, `working_dir`, `hostname`, `restart`, `privileged`, `read_only`, `cap_add`, `cap_drop`, `tty`, `stdin_open`, `healthcheck` (test, interval, timeout, retries, start_period, start_interval, disable), `pull_policy: always`, `depends_on` (short and long form), `network_mode` (`bridge`, `host`, `none`, a network name, `service:<name>`, `container:<name>`) |
| Ports | `ports` with host IP, published port, target port and protocol |
| Service volumes | bind mounts with `:ro`, named volumes with `read_only`, `tmpfs` (target only) |
| Service networks | `networks` with `aliases` (the service name is always added as an alias) |
| Top-level networks | `name`, `external`, `driver`, `driver_opts`, `internal`, `attachable`, `labels` |
| Top-level volumes | `name`, `external`, `driver`, `driver_opts`, `labels` |

### Compose fields that are ignored

These fields have no effect on the container. A deploy goes ahead without them and lists each one by service, and the stack page shows the same list before you deploy to everyone who may deploy the stack (not for files over 64 KiB). `*` stands for the name of a network.

| Field | What happens |
|---|---|
| `profiles` | The service is not deployed, because no profile is ever active. |
| `scale` | Use Scale on the stack page; a deploy keeps the number of containers that run. |
| `deploy.mode` | A host runs the number of containers set with Scale. |
| `deploy.replicas` | Use Scale on the stack page; a deploy keeps the number of containers that run. |
| `deploy.resources` | The container runs without these CPU, memory and device settings. |
| `deploy.restart_policy` | Use restart: instead. |
| `deploy.placement` | Placement only works on a Swarm. |
| `deploy.endpoint_mode` | Endpoint modes only work on a Swarm. |
| `deploy.labels` | Labels of a Swarm service; use labels: for the container. |
| `deploy.rollback_config` | A rolling update rolls back with its own settings. |
| `deploy.update_config.monitor` | A rolling update waits for the healthcheck instead. |
| `deploy.update_config.max_failure_ratio` | A rolling update stops at the first failure unless failure_action is continue. |
| `build`, `dockerfile` | Dockmesh doesn't build images; it uses image: as it is. |
| `pull_policy` | Only always has an effect; otherwise an image is pulled when it is missing. |
| `pull_refresh_after` | An image is pulled when it is missing, or on every deploy with pull_policy: always. |
| `provider` | Dockmesh doesn't run compose provider plugins. |
| `models` | Dockmesh doesn't run models. |
| `jobs` | Dockmesh doesn't run compose jobs. |
| `pre_start`, `post_start`, `pre_stop` | The hook does not run. |
| `cpus`, `cpu_count`, `cpu_percent`, `cpu_period`, `cpu_quota`, `cpu_rt_period`, `cpu_rt_runtime`, `cpu_shares` | The container runs without this limit. |
| `cpuset` | The container may run on every CPU. |
| `mem_limit`, `mem_reservation`, `memswap_limit` | The container runs without this limit. |
| `mem_swappiness` | The host's setting applies. |
| `pids_limit` | The container runs without this limit. |
| `shm_size` | /dev/shm has Docker's default of 64 MB. |
| `ulimits` | Docker's default limits apply. |
| `blkio_config` | The container runs without this limit. |
| `oom_kill_disable` | The kernel may stop the container when memory runs out. |
| `oom_score_adj`, `storage_opt` | Docker's default applies. |
| `devices`, `device_cgroup_rules` | The container gets no access to the device. |
| `gpus` | The container gets no GPU. |
| `runtime` | The container uses Docker's default runtime. |
| `platform` | The image is pulled for the host's platform. |
| `isolation` | Docker's default applies. |
| `credential_spec` | The container runs without it. |
| `security_opt` | Docker's default security profile applies. |
| `group_add` | The user gets no additional groups. |
| `userns_mode` | Docker's default applies. |
| `use_api_socket` | The container gets no access to the Docker API. |
| `umask` | The image's default applies. |
| `sysctls` | The container runs with the default kernel settings. |
| `cgroup`, `cgroup_parent` | Docker's default applies. |
| `pid` | The container has its own process namespace. |
| `ipc` | The container has its own IPC namespace. |
| `uts` | The container has its own host name. |
| `init` | The container starts without an init process. |
| `stop_signal` | The image's stop signal applies. |
| `stop_grace_period` | Docker waits its default of 10 seconds before it kills the container. |
| `logging`, `log_driver`, `log_opt` | The Docker daemon's log settings apply. |
| `annotations` | The container has no annotations. |
| `secrets` | The secret is not mounted. Use an environment variable or a bind mount. |
| `configs` | The config is not mounted. Use a bind mount. |
| `tmpfs` | Nothing is mounted there. Use a volumes entry with type: tmpfs. |
| `volumes_from` | Nothing is mounted. Mount the same named volume in both services. |
| `volume_driver` | Set the driver of the volume under the top-level volumes. |
| `volumes.bind.propagation` | Docker's default applies. |
| `volumes.bind.selinux` | The path is not relabelled; on an SELinux host the container may not be able to read it. |
| `volumes.bind.create_host_path` | Docker creates a missing path as a directory. |
| `volumes.bind.recursive` | Docker's default applies. |
| `volumes.volume.nocopy` | An empty volume is filled with the image's files. |
| `volumes.volume.subpath` | The whole volume is mounted. |
| `volumes.volume.labels` | The volume gets no additional labels. |
| `volumes.tmpfs.size` | The tmpfs has no size limit. |
| `volumes.tmpfs.mode` | Docker's default mode applies. |
| `expose` | Services in the same network reach every port without it. |
| `extra_hosts` | The names are not added to /etc/hosts. |
| `dns`, `dns_search`, `dns_opt` | Docker's DNS settings apply. |
| `domainname` | The container has no domain name. |
| `mac_address` | Docker assigns the address. |
| `links` | The start order is kept, and the service is restarted after a rolling or image update of the linked one unless depends_on names it too. Services reach each other by name, or with networks aliases. |
| `external_links` | Attach both containers to the same network instead. |
| `net` | Use network_mode: instead. |
| `networks.ipv4_address`, `networks.ipv6_address`, `networks.link_local_ips`, `networks.mac_address` | Docker assigns the address. |
| `networks.driver_opts` | The attachment has no driver options. |
| `networks.priority` | Docker chooses the order. |
| `networks.gw_priority` | Docker chooses the default gateway. |
| `networks.interface_name` | Docker names the interface. |
| `networks.use_service_name_alias` | The service name is always an alias. |
| `networks.*.ipam` | Docker chooses the subnet. |
| `networks.*.enable_ipv4`, `networks.*.enable_ipv6` | Docker's default applies. |

`pull_policy`, `scale`, `deploy.mode` and `deploy.replicas` are only listed when they ask for something a deploy doesn't do anyway. `attach`, `develop`, port names and `x-` extensions don't change a container in `docker compose` either and are not listed.

A service without `image:` is refused.

### Compose fields the compose engine refuses

A host with the Compose engine refuses a deploy with one of these fields before anything changes, also when a `pre_start` hook sets it. Most of them would make Dockmesh run programs on the host, read its files or hand out credentials, or need an image build.

| Field | What happens |
|---|---|
| `build` | Dockmesh doesn't build images. Build the image elsewhere, push it to a registry and use image: without build:. |
| `provider` | It runs a program on the host. |
| `models` | It runs a Docker plugin on the host. |
| `use_api_socket` | It gives the container the Docker socket and Dockmesh's registry credentials. Mount the socket under volumes if the container needs it. |
| `labels: com.docker.compose.hook`, `labels: com.docker.compose.hook-index`, `labels: com.docker.compose.replace` | Docker compose marks its own containers with it. |
| `security_opt: seccomp=<file>` | It reads a file of the host. Use seccomp=unconfined or leave it out for Docker's default profile. |

### Relative paths and the staging directory

The compose file is parsed inside a temporary staging directory that is deleted after the deploy. Relative bind mounts are pointed back at the stack's persistent directory, as `docker compose` would mount them:

- On the server's host, `./data:/data` mounts `<stacks root>/<stack>/data`.
- On an agent host, it mounts the agent's copy of the stack directory, `/var/lib/dockmesh-agent/stacks/<stack>/data` with the agent's default data directory.

The same applies to the `file:` of top-level `configs` and `secrets` and to `build.context`, which Dockmesh parses but does not use (see the list above). A path that climbs out of the stack directory, such as `../shared:/shared`, resolves next to it (`<stacks root>/shared`), on the server and on agents alike. The deploy goes ahead and lists each such path with the host path it points to.

Data in such a directory on the server's host is part of every stack and system backup, because both archive the stack directory. Data on an agent host is not backed up; use named volumes there.

### Files next to compose.yaml on agent hosts

A deploy to an agent carries the other files of the stack directory on the server along, such as `./html/index.html` or `./nginx.conf` from the stack folder or from a [git source](../features/git-sources.md), and the agent writes them into its copy of the stack directory before the containers start. File modes are kept. `.env`, the compose files, override files, `.git` and Dockmesh's own files are not copied; neither are symlinks, special files and files the server can't read.

- **Size:** at most 8 MiB and 2000 files and directories per stack. A larger stack directory is refused with a message that names its largest files. Keep data in a volume and large files in the image.
- **What the agent changes:** it remembers what it wrote, outside the stack directory. A file is replaced only while it still holds what Dockmesh wrote last time, and a file deleted on the server is removed on the next deploy under the same condition, together with the directories Dockmesh created once they are empty. A file a container wrote or changed is never overwritten or removed. Files that are kept this way are listed after the deploy with the reason, for example a directory where a file should be: Docker creates one when a bind source like `./nginx.conf` is missing, so remove that directory on the host once and deploy again. Stacks deployed before their files reached the agent may also have a directory Docker created as root, such as `html/` for `./html:/usr/share/nginx/html`; the agent can't write there, and the deploy names the directory and the `chown` command that hands it to the agent.
- **Older agents** still receive only `compose.yaml` and `.env`. The deploy works as before and says how many files the agent missed; update the agent from the **Hosts** page.

### Other files next to compose.yaml

`env_file:` (also with `format: raw`), `label_file:`, `include:` and `extends.file` may name files inside the stack folder, as in `docker compose`, on the server's host and on agent hosts. A path that leaves the folder, through `..`, an absolute path, `~` or a symlink, is refused with a message that names it. This also works with an active [environment override](#environment-overrides), for the files the override names as well.

The server reads these files from its stack folder once per deploy, scale or rolling update and deploys from exactly those bytes; an agent gets those bytes with the request and never uses its own copy of them, which a container may have changed. A stack may name at most 128 such files; a file named in several places counts each time. Together they may be at most 2 MiB for an agent host. Dockmesh records their checksums like those of `compose.yaml`: a file nobody confirmed yet, or one that changed outside Dockmesh (for example through a container that mounts the stack folder), makes a deploy from the UI ask first and lists the file (the API answers `409` with `code: modified_outside`). A git auto-deploy is held back with a notice until someone deploys the stack by hand.

An `env_file` with `required: false` may be missing, and so may the `.env` next to an included file. If you confirmed such a file once and it then disappears or can't be read, the next deploy or image update asks too, because the containers would start without its variables, and the auto-scaler pauses. A file that never existed is not reported.

Agents older than the server refuse such a stack with a message that names the files and asks to update the agent from the **Hosts** page. Until then, move the variables of such an `env_file` into the stack's environment and use `env_file: .env`; this also works while the environment is stored encrypted as `.env.age`.

On hosts whose agent is older than the server, the server checks the compose file before sending it, without reading any other file: `env_file:` must be a relative path inside the stack folder, without `..`, `~` or variables, and `include`, `label_file`, `extends` from another file, top-level `jobs`, compose keys written in upper case and explicit YAML tags such as `!reset`, `!override` or `!!merge` are refused. Such a deploy or scale answers with a hint to upgrade the agent from the **Hosts** page.

Stacks deployed by earlier versions may still run with bind mounts into an old staging directory, which no longer exists on disk. Admins get a notice per stack ("Redeploy stack … on …"); on agent hosts, upgrade the agent first. The next deploy moves the files the old container wrote into the stack directory, if that directory is still empty, and then recreates the container. If the copy fails, the deploy stops, the old container is started again, and admins get a notice. Scaling and rolling updates are refused until the stack has been redeployed.

When an environment override is active, the server merges the files first and keeps relative paths such as `./html` or `../shared` relative, so the host that deploys resolves them against its own stack directory, the same as without an override. Agents older than the server get the paths resolved against the server's stack directory instead, which usually does not exist on the agent host; update the agent from the **Hosts** page.

## Environment overrides

An override file `compose.<env>.yaml` sits next to `compose.yaml`. `<env>` starts with a lowercase letter or digit and may contain lowercase letters, digits, `-` and `_`. On deploy, Dockmesh merges `compose.yaml` with the override chosen for that deploy, or with the stack's default override from `.dockmesh.meta.json`. The merge uses the stack's `.env` together with the global variables for interpolation. Git auto-deploys and migrations apply the default override too, but only if the last manual deploy used that override with the same file content; otherwise they are refused until you deploy the stack once by hand. Deploy history stores the base file and the override name, and a rollback applies the override again. See [Environment variables](../features/environment-variables.md).

## Related

- [Stacks](../features/stacks.md): creating, editing, deploying, rollback and adopt in the UI
- [Scaling](../features/scaling.md): running more than one container per service
- [Git sources](../features/git-sources.md): keeping a stack in sync with a repository
- [Migration and drain](../features/migration-and-drain.md): moving a stack to another host
