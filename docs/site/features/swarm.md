---
title: Docker Swarm
description: Add a Docker Swarm as a cluster, deploy and update stacks on it, and manage its workers, networks, secrets and configs.
---

Dockmesh can add a Docker Swarm as a cluster, show it and deploy stacks to it. The **Hosts** page shows the cluster's state and its linked node hosts, the cluster page its nodes, services, tasks, stacks, networks, secrets and configs and how the work is spread over the nodes, and the **Topology** page its services and overlay networks. The API also lists its stack volumes and streams service logs. Dockmesh deploys a stack to the Swarm as `docker stack deploy` would ([Deploying a stack to a Swarm](#deploying-a-stack-to-a-swarm)); it shows Swarm's update state per service and can roll back or resume an update, can scale replicated services, can set a node to active, pause or drain ([Node availability](#node-availability)), can add a host as a worker ([Adding a worker](#adding-a-worker)), remove a worker and rotate the join tokens ([Removing a worker](#removing-a-worker)) and can create and remove overlay networks ([Overlay networks](#overlay-networks)). A proxy site can point at a Swarm service ([Swarm services](./reverse-proxy.md#swarm-services)). It lists secrets and configs with the services that use them, deploys the secrets and configs a stack defines itself and creates, rotates, pushes, copies and deletes secrets and configs on the cluster page ([Secrets and configs](#secrets-and-configs)). It does not add or remove managers or change secrets and configs created outside Dockmesh.

Hosts that are not Swarm nodes are unaffected. On a host that is a Swarm node, Dockmesh leaves the Swarm's task containers alone, refuses to migrate Swarm stacks and labels Swarm stack volumes and networks, even before a cluster exists. The Hosts page then offers to create one. Everything else on this page needs a cluster.

What Dockmesh can't do on a cluster is listed under [Not supported yet](#not-supported-yet).

## What Dockmesh shows

- **Clusters.** When a host manages a Swarm, the **Hosts** page shows "Docker Swarm detected" to users with `clusters.create`; **Create cluster** adds the Swarm as a cluster. Dockmesh never creates a cluster on its own. The Hosts page shows the cluster as one expandable row with its state and its linked hosts. See [Docker Swarm clusters](./multi-host.md#docker-swarm-clusters).
- **Cluster page.** The cluster's name opens a page with the state and resilience, the workload distribution per node or per service with a hint when one node runs markedly more than its share, and tabs for nodes, services (grouped by stack, with CPU and memory), tasks (failed and restarting ones marked), stacks, networks, secrets and configs. See [Cluster page](./multi-host.md#cluster-page).
- **Nodes, services, tasks and networks.** The cluster page and the API read them through the cluster's manager ([Reading a cluster through the API](./multi-host.md#reading-a-cluster-through-the-api)). A service shows its environment variable names but never their values, and its secrets and configs by name only.
- **Service logs.** Through the API, one WebSocket streams the logs of every task of a service, each line with its task and node. Tasks on nodes without an agent are included, as long as their log driver is one Docker can read back, such as `json-file`, `local` or `journald` ([Service logs](./multi-host.md#service-logs)).
- **Topology.** The **Topology** page can show a cluster's services and the overlay networks they attach to ([Networks](./networks.md)). The page offers a cluster to users with Hosts: View, Networks: View and Stacks: View on it.
- **Stack volumes.** Volumes and networks created by `docker stack deploy` show as **Swarm stack** with the stack's name on the node hosts ([Volumes](./volumes.md)). The API lists per stack which linked hosts (nodes with an agent) hold a copy of each volume ([Reading a cluster through the API](./multi-host.md#reading-a-cluster-through-the-api)).
- **Task containers.** On any host that is a Swarm node, with or without a cluster, the containers Swarm runs for a service are not image-updated, recreated or restarted by Dockmesh; **Replace task** stops one so Swarm starts a new task ([Swarm task containers](./image-updates.md#swarm-task-containers)).
- **Agent upgrades.** Agents on the managers of one cluster are upgraded one after another: the next once the previous has reconnected, or after five minutes ([Upgrading agents](../operations/upgrade.md#upgrading-agents)).

## Agent version

The agents on the Swarm's managers have to run 0.6.0 or newer; update them from the **Hosts** page right after the server. A manager with an older agent can't prove its node identity, so Dockmesh doesn't deploy through it, and without a verified manager it can't deploy at all. When an agent lacks something a stack needs, the preview names the hosts to update and the API answers `409` with code `swarm_agent_too_old`. Agents on workers are needed only to show those hosts, their containers and their CPU and memory.

## Deploying a stack to a Swarm

The page of a stack on a cluster shows the cluster, its services with their running and wanted tasks, and the actions below. A stack's host actions (stop, migrate) are not offered there.

On a stack's page, **Preview Swarm deploy…** converts its compose file for a cluster and lists what Dockmesh refuses and warns about. When the stack is deployable, **Deploy to …** deploys exactly the plan the preview showed; if the files, the active environment or the global environment changed since, the deploy asks for a new preview.

- **Through a verified manager.** The deploy goes through a manager whose agent proved its node identity ([Node identity](./multi-host.md#node-identity)), or the server's own host when it is a manager. A manager that is offline is skipped before anything is written.
- **Like `docker stack deploy`.** Services are named `<stack>_<service>` and networks `<stack>_<network>`. Images are pinned to their digest. Registry credentials Dockmesh holds for the manager are sent along and stored in the service, as with `--with-registry-auth`, so every node that runs a task can pull. External networks, secrets and configs must exist on the Swarm; secrets and configs the stack defines itself are created by the deploy ([Stack secrets and configs](#stack-secrets-and-configs)).
- **Only its own objects.** Dockmesh updates only services and networks it created for the stack. A service or network with the same name created by `docker stack deploy` or by hand refuses the deploy, and so does an existing network that is less isolated than the file asks for (not internal or not encrypted). Other differences leave the network as it is; the API's deploy answer lists them, the UI doesn't show them.
- **The outcome as it is.** A write that fails stops the deploy; the writes before it stay. When the manager does not answer, Dockmesh does not send the write again to another manager: it reads the services back from the cluster and shows per service whether it runs the new spec.
- **Leftovers.** Services Dockmesh deployed for the stack and networks it created that the file no longer has are listed in the preview. A deploy leaves them running unless **Remove these … after the deploy has applied** is ticked; they are removed only after every write of the deploy was applied, and only objects Dockmesh created for this stack. A new leftover after the preview asks for a new preview.
- **Same target.** A stack deployed on a host is not moved to a cluster, and a stack on a cluster is not deployed on a host. Dependencies must already run on the same cluster.
- **Environment.** The deploy uses the stack's active environment. Its values are part of the service specs, readable with `docker service inspect` on a manager; use Swarm secrets for real secrets.

## What a Swarm deploy refuses

The preview lists every refusal and warning that comes from the compose file, with the service, the key and the reason. Conflicts on the cluster, missing external objects, dependencies and a stack that already runs on a host are checked when you deploy, before anything is written. Common refusals:

| In the compose file | Instead |
|---|---|
| `build` without `image` | Build and push the image, then set `image` |
| `privileged`, `devices`, `gpus`, `pid`, `ipc`, `volumes_from` | Not possible for Swarm services |
| `network_mode`, or the `host`, `bridge` or `none` network | Attach the service to an overlay network |
| `links`, `external_links` | Service names or `networks.<name>.aliases` |
| `depends_on` with a condition such as `service_healthy` | Let the service retry until its dependency is up |
| A port bound to one address (`127.0.0.1:8080:80`) | Don't publish the port; reach the service over an overlay network. Without the address, Swarm publishes it on every node |
| Relative bind mounts (`./data:/data`) | A named volume, or an absolute path with a placement constraint |
| `tmpfs` | `volumes` with `type: tmpfs` |
| `mem_limit`, `cpus` | `deploy.resources.limits` |
| `security_opt`, `shm_size` | Not converted |
| A network with `driver: bridge`, an IPAM `gateway`, or a `name:` that doesn't start with `<stack>_` | An overlay network with the default name, or an external one |
| Fixed IP or MAC addresses | Service names |
| A secret with `file:` | `environment: <VAR>` with the value in the stack's environment |
| `driver`, `driver_opts` or `template_driver` on a secret or config | An external secret or config |

Warnings don't stop a deploy. They name ignored keys (`container_name`, `expose`, plain `depends_on`), how `restart` is translated, and storage that stays on one node: a `local` volume or a bind mount doesn't follow a task to another node. Use shared storage or pin the service with a placement constraint. Set `deploy.replicas` instead of `scale`, which only takes effect when the service has a `deploy` section.

A deploy reads `compose.yaml`, the active override, the stack's environment and the files named by `env_file`:

- Paths are relative to the stack folder on the Dockmesh server. Paths outside it are refused. `format: raw` works as in `docker compose`.
- A missing file is refused unless the entry has `required: false`.
- Variables under `environment` win over those in a file, and a later file wins over an earlier one.
- Files are parsed as `docker compose` does: quotes are removed and `${VAR}` is replaced. `docker stack deploy` keeps both as written.
- The first deploy with an env file asks to confirm it, and so does one after the file changed outside Dockmesh.

The preview names environment variables but hides their values. `include` and `extends` of other files are refused; move their services into `compose.yaml`.

## Changes made outside Dockmesh

When a service of a Dockmesh stack is changed on the cluster, for example with `docker service update` or `docker service scale`, the stack page shows **Changed outside Dockmesh** with what differs per service, and the cluster page marks the service and its stack. Image, replicas, ports, networks, mounts and placement constraints show both values, environment variables and labels only their names. Scaling in Dockmesh never counts as a change. Dockmesh restores nothing by itself; there are two ways to resolve it:

- **Redeploy from the files** opens the deploy preview, which lists the changes. The deploy overwrites them only when **Overwrite the changes made outside Dockmesh** is ticked; without it the API answers `409` with code `swarm_changed_outside`. A service scaled outside Dockmesh goes back to the count Dockmesh last set, unless the file sets one.
- **Keep running state** rewrites the changed services' entries in `compose.yaml` from what runs and moves all their environment values into new variables in the stack's environment file (encrypted unless `DOCKMESH_SECRETS_ENCRYPT_ENV=false`), after showing the changes to the file. Comments and variable references in those entries are lost. Nothing on the cluster changes and no task is replaced. Commands, healthchecks and labels end up readable in `compose.yaml`. It is refused when the stack's files changed outside Dockmesh, when the stack deploys with an environment override, when its files come from git, when a changed service still runs an older value of one of the stack's own secrets or configs, or when the file can't hold every running setting exactly; edit the file by hand then.

A service replaced by `docker stack deploy` shows as **no longer marked as deployed by Dockmesh**. Dockmesh refuses to deploy over it, and it can't be kept or adopted again. The cluster page shows the stack as External until then. To get it back, remove it on a manager with `docker service rm <stack>_<service>` and deploy the stack from Dockmesh; the service is down in between.

If the changes can't be read, the page says why and a deploy asks for an extra confirmation. A new image under the same tag and a secret swapped under the same name are not detected.

## Updates, rollback and resume

The cluster page's **Services** tab shows Swarm's update state next to each service while it isn't completed: *updating*, *update paused*, *rolling back*, *rollback paused* or *rolled back*, with Swarm's reason as the tooltip. Swarm pauses an update when tasks of the new spec fail, as the service's `update_config` says (`failure_action: pause` by default). For services of a Dockmesh stack:

- **Roll back** asks Swarm to roll the service back to its previous spec, Swarm's own rollback as `docker service rollback` does it. It needs Stacks: Operate on the stack's cluster (the Operator role has it): going back to a known state is a safety action. If the previous spec uses a Swarm secret or config that doesn't belong to the stack, it also needs Swarm secrets & configs: View on the cluster, as the deploy does.
- **Resume** continues a paused update with the same spec and image for the tasks it hasn't reached yet. If the cause is still there, Swarm pauses again; to change what is rolled out, edit the file and deploy. Resuming makes the spec being rolled out the service's previous spec, so a later **Roll back** no longer returns to the spec before this update; roll back instead of resuming to get there. It needs Stacks: Deploy.

Both go through a verified manager and are audited. While Swarm rolls a stack's services out after a deploy, rollback or resume, Dockmesh holds the stack, so no second deploy or resume starts on top of it; **Roll back** is still possible, a paused update frees the stack, and after 30 minutes it is freed anyway. Roll back is offered only when the service's previous spec is one Dockmesh deployed, so not right after adopting a stack. External stacks are read-only.

The previous spec is the one before the last deploy or scale, so after scaling **Roll back** only restores the old count. If the previous spec mounts one of [Dockmesh's own volumes](./volumes.md), only an admin can roll back. The same applies while the manager's agent is older than 0.7 and doesn't report those mounts. After a rollback it isn't offered again; deploy to change the service.

## Image updates of Swarm services

The background update check also checks the images of every service on a cluster and lists newer ones on the **Updates** page under **Swarm services** (see [Image updates](./image-updates.md#detection)). On the cluster page's **Stacks** tab, **Check images** on a Dockmesh stack compares the digest each service is pinned to with the digest its registry has now. The lookup goes through a verified manager with the registry credentials Dockmesh holds for it; nothing is written. **Update** then deploys the stack's files again, the same deploy as from the stack page: every image is resolved to its current digest and Swarm rolls the changed services out as their `update_config` says. A failure pauses the update or rolls it back as configured (`failure_action`), and the **Services** tab shows the state with Swarm's reason ([Updates, rollback and resume](#updates-rollback-and-resume)). If the stack's files changed outside Dockmesh, the update sends you to the stack page to review them first; it also fails when services were changed on the cluster outside Dockmesh, until you resolve that on the stack page. Dockmesh never swaps the containers of a Swarm service itself. Checking and updating need Stacks: Deploy on the stack's cluster.

## Scaling a service

**Scale** on a replicated service of a Dockmesh stack sets its replica count, 0 to 100; Swarm starts or stops tasks until the service runs that many. Tasks that can't be placed stay pending, and the **Tasks** tab shows Swarm's reason (for example no node left under `max_replicas_per_node`). A service that looks like a database with mounted volumes asks before it scales above one, as on hosts. The host-stack checks for `container_name` and published host ports don't apply: Swarm's routing mesh shares a published port between tasks. A stack being migrated can't be scaled, and neither can a service whose update is still running or paused: any change to the service would restart the paused rollout, so resume, roll back or deploy first. When the compose file sets `deploy.replicas`, the next deploy sets the service back to that count; a notification says so after scaling. Scaling is also refused while the stack's files changed outside Dockmesh. Scaling needs Stacks: Deploy on the stack's cluster.

## Node availability

The node menu on the cluster's **Nodes** tab sets a node to one of Swarm's three availabilities:

- **Active**: Swarm may place tasks on the node.
- **Pause**: the tasks on the node keep running, but Swarm places no new ones there.
- **Drain**: Swarm stops the node's tasks and starts them on other active nodes. Containers that are no Swarm task, host stacks included, keep running; use **Move host stacks off this host** (on the node menu and the host page) for those.

Active and pause apply at once. A drain shows a preview first: for each service with a task on the node, whether its tasks find another node, only some of them ("only 2 of 3 replicas can run"), or none ("no node left"), with the reason per node: down or not active, a placement constraint, the image's platform, `max_replicas_per_node`, the CPU and memory reservations, or a host-mode port already in use. A global service just loses its task on the node. Tasks that find no node stay pending until one can take them. The preview also warns about data that stays on the node: a bind mount or a volume that is not shared storage (NFS, CIFS or a volume plugin) starts empty elsewhere. It is a prediction from one manager's view, made like Swarm's scheduler decides; Swarm itself places the tasks.

The drain is sent with the preview you confirmed. When the cluster changed in between so that the preview would differ, Dockmesh shows the new one and asks again. Only the node's availability changes, through a verified manager whose agent is 0.7.0 or newer; a concurrent change to the node fails instead of being overwritten.

Refused, with the reason:

- pausing or draining the last node that is active and ready;
- any change while the cluster has no quorum or no manager can be reached.

Draining a manager does not touch the Raft quorum; when no manager stays active, the preview says that the managers keep the quorum but run no tasks. While a node is paused or drained, an info notice for users with Hosts: Manage on everything names it, so a node left in maintenance shows up; it ends when the node is active again, also when someone changed it with `docker node update`. The node list shows each node's platform and labels, which placement constraints match against. Every change is recorded as `cluster.node_availability` with the preview's counts.

## Adding a worker

**Add worker…** on the cluster's **Nodes** tab joins a host to the Swarm as a worker. The host needs a Dockmesh agent of 0.7.0 or newer (or it is the server's own host), runs Linux and is in no Swarm; the dialog lists the other hosts with the reason they can't join.

**Check** runs a preflight from that host: it opens a TCP connection to every reachable manager on 2377 and 7946 (3 seconds each) and lists the result per port. Dockmesh only connects to the addresses the managers report and only to these two ports. UDP 7946 and the overlay data path port (4789 unless the Swarm was created with another one) can't be checked by connecting; the dialog names them, and they must be open between all nodes. A closed TCP port refuses the join with the address and port. A host whose Docker major version differs from a manager's gets a warning, not a refusal.

**Join** repeats the checks, then reads the worker join token on a verified manager and passes it to the host's agent, which joins the Swarm. The token stays inside that one request: it is never shown, stored, logged or written to the audit log. When Docker can't choose the address the node advertises (a host with several networks), the dialog asks for the advertise address; the data path address is optional. Dockmesh waits up to a minute for the node to be ready, then links the host to the cluster and proves its node identity as for any other node. A node that isn't ready in time is reported with its state; it is linked once it is ready.

Joining needs `clusters.nodes` (Hosts: Manage on everything) and Hosts: Manage on the joining host. Managers are not added here; promote a worker or join a manager with the Docker CLI. Dockmesh never rotates the join tokens on its own, so joins made with the CLI keep working; rotate them by hand when one got out ([Rotating the join tokens](#rotating-the-join-tokens)). Every join is recorded as `cluster.node_join` with the host, the node id, the addresses and how many checks passed.

## Removing a worker

**Remove from cluster…** in a worker's menu on the **Nodes** tab takes it out of the Swarm. The dialog says how before anything changes:

- **A worker with a Dockmesh agent of 0.7.0 or newer** that is online: Dockmesh drains it (the dialog shows the drain preview, with the data that stays on the node), waits until it runs no task (up to 5 minutes), has its agent run `docker swarm leave`, waits up to 60 seconds until the managers list the node as down and then removes it from the node list. The host stays in Dockmesh as a standalone host and is no longer shown as a member of the cluster.
- **A worker that is down** (switched off, or it left with the CLI) is only removed from the node list, with or without an agent. If the machine comes back, run `docker swarm leave` on it.

Refused:

- managers: demote the node first with `docker node demote`. Dockmesh never sends a leave to a manager;
- a worker that is still running but has no agent, or whose agent is offline or older than 0.7.0: install, start or update the agent, or run `docker swarm leave` on the node and remove it once it is down;
- the last active node that is ready, as for a drain.

Dockmesh never forces a leave or a remove: a forced remove of a running node would leave a machine that still thinks it belongs to the Swarm. The remove runs as an operation; its dialog shows each step, and it can be cancelled while Dockmesh waits for the tasks. A cancel, and every step that fails after the drain, leaves the node drained; set it to active to run tasks on it again. The manager agent needs 0.7.0 or newer as well.

### Rotating the join tokens

**Rotate join tokens…** on the **Nodes** tab replaces the worker and the manager join token. Nodes in the Swarm stay; a token copied earlier, for a `docker swarm join` on the command line, no longer works, and joins through Dockmesh read the new one. The tokens are never shown, logged or written to the audit log.

Removing a worker and rotating the tokens need `clusters.nodes` (Hosts: Manage on everything); the remove preview needs Hosts: View on the cluster. They are recorded as `cluster.node_remove` (node, host, the steps done, never forced) and `cluster.join_tokens_rotate`.

## Secrets and configs

The cluster page's **Secrets** and **Configs** tabs list the Swarm's secrets and configs: name, who created them (a stack, Dockmesh, or outside Dockmesh), the services that use them and their age. A service that uses one only in its previous spec, the one `docker service rollback` returns to, is marked *previous version only*. Click a name for its id, labels (configs only), driver, the other versions of the same stack object and the full list of services with the file name inside the container.

- **Values.** A secret's value is never read or shown. A config's content is shown on request with **Show content** to users with the extra **Read Swarm config contents** (`configs.read`); every read is written to the audit log (`cluster.config_read`). Configs are readable by anyone with Docker access, so put sensitive values into secrets.
- **Created outside Dockmesh.** Secrets and configs created with `docker secret create` or `docker config create` are marked *read-only*. Dockmesh lists them and stacks can use them as `external: true`, but it never changes or removes them.
- **Created by a stack.** Secrets and configs a stack defines itself are listed with the stack's name and can't be removed by hand; remove them from the compose file and deploy ([Stack secrets and configs](#stack-secrets-and-configs)).
- **Created on the cluster page.** Secrets and configs created with **New secret** or **New config** are listed as created in Dockmesh, with their Swarm name `<name>_v<version>` ([Secrets and configs on the cluster page](#secrets-and-configs-on-the-cluster-page)).
- **Using secrets and configs in a deploy.** A stack that references an external Swarm secret or config deploys only for users who also have Swarm secrets & configs: View on the cluster. Otherwise someone with Stacks: Deploy on one stack could mount any secret or config of the cluster into a service and read it through a terminal or the logs. The preview names them and refuses the deploy. The same holds the other way round: Stacks: Deploy together with this View level on a cluster can read every secret and config there by mounting it, so give both only to people you would trust with the values.
- **Agent version.** The lists need a manager whose agent is 0.7.0 or newer; with an older one the tabs say so.

### Secrets and configs on the cluster page

**New secret** and **New config** on the cluster page's tabs create a secret or config for every stack on the cluster to use. Type the value or load it from a file (binary files work). Docker takes at most 500 KB per secret and 1000 KB per config.

- **Stored by Dockmesh.** Dockmesh keeps the value sealed with the secrets key, so it can create it again: after it was removed with the CLI, or on a rebuilt Swarm. A secret's value is never shown again, also not in the API, the logs or the audit log. Configs are readable by anyone with Docker access anyway.
- **Secrets need encryption.** While secrets encryption is off (`DOCKMESH_SECRETS_ENCRYPT_ENV=false`), **New secret** is disabled and the API refuses it, so no secret value is ever stored as plain text. Configs work either way; they are stored as plain text then.
- **Names.** A name has at most 56 letters, digits, `.`, `-` or `_` and doesn't end in `_v<number>`. The Swarm gets it as `<name>_v1`, labelled `dockmesh.object=ui`. A name the Swarm already has, as `<name>` or `<name>_v<number>`, is refused, whoever created it.
- **Using it in a stack.** Reference it as external with its name:

  ```yaml
  services:
    api:
      image: registry.example/api:1
      secrets: [shared_token]
  secrets:
    shared_token:
      external: true
      name: shared_token
  ```

  A deploy to this cluster mounts the current version (`shared_token_v1`) as `/run/secrets/shared_token`; the file name inside the container is the compose key and doesn't change with the version. A name that matches nothing created on the cluster page stays a plain external reference, as before. Referencing it needs Swarm secrets & configs: View on the cluster, as for every external secret.
- **Missing in the Swarm.** When the Swarm lacks the current version, the list marks it *missing in Swarm*. **Push to Swarm** in the row's menu (or **Push … missing to Swarm** above the list) creates it again from the stored value.
- **Copy to cluster.** A Swarm that was rebuilt (`docker swarm init` again) has a new id and so becomes a new cluster in Dockmesh. **Copy to cluster…** copies the value to the new cluster as version 1 there; it needs Swarm secrets & configs: Manage on both clusters. When no manager of the old cluster answers, its tabs still list what Dockmesh stores, so the copy works without the old Swarm. The original stays until you delete it.
- **Delete** removes every version from the Swarm and erases the stored value. It is refused while a service uses a version in its current or previous spec (the answer names the services if you can view the cluster's stacks) or while a Dockmesh stack on the cluster references it; remove it from those stacks first.
- **Removing the cluster from Dockmesh** erases the stored values of its secrets and configs, every version; the delete dialog says how many. Only system backups made before still have them. The next start of Dockmesh compacts its database, which clears what is left of them in the file. The secrets and configs in the Swarm itself stay and services keep working, but when you add the same Swarm again they are listed without a stored value, so Dockmesh can't push, copy or rotate them. To move values to a rebuilt Swarm, use **Copy to cluster…** before you delete the old cluster. Deleting needs `clusters.create`, and on a cluster with stored values also `secrets.manage` for secrets and `configs.manage` for configs (Swarm secrets & configs: Manage) on the cluster; the dialog names the permission you are missing.
- **Missing notice.** While the current version is missing in the Swarm, users with Swarm secrets & configs: Manage get a warning notice naming the secret or config and the cluster. It goes away once the version is back.
- **Audit.** Creating, pushing, copying, rotating and deleting are written to the audit log (`cluster.secret_create`, `cluster.config_create`, `cluster.secret_push`, `cluster.config_push`, `cluster.object_copy`, `cluster.secret_rotate`, `cluster.config_rotate`, `cluster.secret_remove`, `cluster.config_remove`) with the name and version, never a value or a secret's size.
- **Agent version.** Creating, pushing, rotating and deleting go through a manager whose agent is from this release or newer; an older one is named in the error.

### Rotating a secret or config

Docker can't change the value of a secret or config, so **Rotate…** in the row's menu creates the next version (`shared_token_v2`) and moves the services to it:

- **Preview.** The dialog lists every service whose current spec uses a version, with the version it uses. Services of Dockmesh stacks are always switched. Services not deployed by Dockmesh are switched only when you tick them; the ones you leave unticked keep the old version.
- **Switch.** Each service gets the new version under the same file name, uid, gid and mode, and Swarm rolls it out by its `update_config`. A stack's next deploy mounts the same version, so the stack doesn't show a change made outside Dockmesh. The stack is locked while its service rolls out.
- **Without downtime.** A service with more than one replica, or with `update_config.order: start-first`, keeps answering during the rotation. A service with one replica that stops first restarts once with a short gap; the preview says so.
- **Partial rotation.** A service whose own update is still running, whose stack is busy with a deploy, or whose switch failed stays on the old version. The list then shows *v2 rolling: 2 switched, 1 not* on the current version, and **Switch the rest** in the row's menu moves the remaining services. Nothing is rolled back automatically.
- **Old versions.** An old version is removed once no service names it in its current or previous spec, so Swarm's own rollback keeps working: the current and the previous version exist, older ones go at the next rotation or deploy. Once every service that uses it has been deployed or updated again, only the current version is left. The stored value of a removed version is erased.
- **Who can.** Rotating needs Swarm secrets & configs: Manage on the cluster. The service names in the preview are shown only to users who can view the cluster's stacks; for others, only the Dockmesh services are switched.

To rotate a stack's own secret, change its value in the stack's environment and deploy; the new value gets a new name and the same rollout ([Stack secrets and configs](#stack-secrets-and-configs)).

### Stack secrets and configs

A stack can define its own secrets and configs; the deploy creates them on the Swarm:

```yaml
services:
  api:
    image: registry.example.com/api:1
    secrets: [db_pw]
    configs:
      - source: app_conf
        target: /etc/app.conf
secrets:
  db_pw:
    environment: DB_PW      # the value comes from the stack's environment
configs:
  app_conf:
    file: ./app.conf        # a file in the stack folder, at most 500 KB
```

- **Where the value comes from.** A secret takes it from a variable of the stack's environment (`environment:`), never from a file, so it is stored encrypted with the stack's environment. A config takes it from `environment:`, from inline `content:` or from a `file:` inside the stack folder. `docker stack deploy` supports neither `environment:` nor `content:`; Dockmesh does. A missing or empty variable, a file outside the stack folder and a value over 500 KB are refused in the preview.
- **Names.** Each object is named `<stack>_<key>_<hash>` (or `<name>_<hash>` with `name:`), where the hash comes from the value. It is keyed with a value only this Dockmesh server knows, so the name can't be used to guess the value. Configs deployed with v0.7.0-rc.1 have a hash without a key; they keep their name, and their services keep running, until the value changes. The file inside the container keeps the name the compose file gives it (`target`, by default the key). A name longer than 64 characters is refused; shorten the stack or key name or set `name:`.
- **Changing a value.** Change the variable or the file and deploy. The new value is a new object; Swarm rolls the services over to it as their `update_config` says, so with `order: start-first` or more than one replica there is no gap. The preview shows each object as *new*, *unchanged* or *new version*, the services that use it and, for configs, the size, but never a value.
- **Old versions.** Before a deploy and once its rollout has finished, Dockmesh removes the stack's secrets and configs that no service uses in its current or previous spec, so the current and the previous version stay and `docker service rollback` keeps working. Nothing is removed while a service of the stack is updating, rolling back or paused; the next deploy whose rollout completes removes what was left, also after a server restart. The previous version does not stay when you deploy again without a change: that moves the previous spec on too, and a rollback no longer returns to the old value. Each removal is audited (`cluster.secret_remove`, `cluster.config_remove`).
- **Config files.** A config's `file:` is tracked like the stack's other files: a change made outside Dockmesh is listed in the preview and needs a confirmation before the deploy.
- **Permissions.** The stack's own secrets and configs need only Stacks: Deploy, since their values are in the stack's files and environment. External ones need Swarm secrets & configs: View on the cluster as well.
- **Deleting the stack** removes the secrets and configs Dockmesh created for it, after its services. Ones created with the CLI stay.
- **Agent version.** The managers' agents need 0.7.0 or newer; with an older one the preview names the hosts to update.

## Overlay networks

The cluster's **Networks** tab lists the Swarm's networks. **New network** creates an overlay network on the whole cluster through a verified manager whose agent is 0.7.0 or newer:

- **Name**: letters, digits, `.`, `_` and `-`. Refused: `ingress`, `docker_gwbridge`, `bridge`, `host`, `none`, `default`, names starting with `dockmesh`, the `<stack>_` prefix of a stack on the cluster (it belongs to that stack's networks) and a name another network already has.
- **Attachable** (off by default): standalone containers on any node can join, also containers of users who only have a role on that host.
- **Encrypted** (off by default): IPsec between the nodes. In our lab (VMs with 2 vCPUs, one TCP stream between two nodes) an encrypted overlay carried about 3.4 Gbit/s where the same overlay without encryption carried about 6.3 Gbit/s, so plan for roughly half the throughput. The firewall must allow ESP (IP protocol 50) between the nodes, and it does not work with Windows nodes. Every node needs Docker 23.0.3 or 20.10.24 or newer: older engines could send the traffic of an encrypted overlay unencrypted, so the create is refused while a node runs one and names it.
- **Internal** (off by default): no traffic leaves the network.
- **Subnet** and **Gateway** (optional, IPv4): the subnet must not overlap another Swarm network or hold a node's address. Empty lets Docker pick one.
- **Labels** (optional). Dockmesh adds `dockmesh.network` with the creating user's id; it only marks where the network came from and grants nothing.

A network's name opens what it is and what uses it: services, the stack that created it, Dockmesh stacks on the cluster that name it as `external:`, and standalone containers attached on nodes with an agent. **Remove network** is refused, naming what holds it, for:

- `ingress`: recreating it is a CLI task with all services stopped;
- a network a stack created: remove it from the stack's compose file and deploy again (for a stack deployed outside Dockmesh, use the CLI);
- a network that services use, that a Dockmesh stack on the cluster names as external (its next deploy would fail), or that standalone containers on a node with an agent use;
- any network while a Dockmesh stack on the cluster has a compose file that can't be read, since it might name the network. The message names the stack: fix its compose file until its Swarm deploy preview shows no error, or delete the stack, then remove the network again. Stacks you can't view are only counted; someone who can view them has to fix them.

Nodes without an agent can't be checked; the manager itself still refuses while containers there use the network, and the dialog says how many nodes weren't checked. Services and stacks are named only with Stacks: View on the cluster and containers only with Containers: View on them; the rest is counted. External references and standalone containers are listed for users who may remove the network (Networks: Manage on the cluster); others see the services and the owning stack. Labels of a stack's network show only with Stacks: View on that stack. Creating is recorded as `cluster.network_create` and removing as `cluster.network_remove`. Pruning cluster networks is not offered.

The host network routes don't act on the Swarm's networks: on a node host, **Create network** offers no `overlay` driver and links to the cluster page, the API creates only `bridge`, `macvlan` and `ipvlan` networks there, deleting a network with Swarm scope is refused, and **Prune empty** removes only the host's own unused networks ([Networks](./networks.md)).

## Deleting a stack

**Delete stack…** on a stack on a cluster lists what goes and asks for the stack's name. Dockmesh then removes the services it deployed or adopted and the networks, secrets and configs it created for the stack, through a verified manager, and after that the stack's files. It also works when someone already removed the stack with `docker stack rm`.

- **Volumes stay** on the nodes with their data.
- Other services and networks of the stack stay too, such as the networks of an adopted stack; the dialog names them. Secrets and configs from the cluster page or created outside Dockmesh stay as well, also when only this stack used them. A secret or config of this stack that a service outside the stack still uses stays too; the dialog names it, and once nothing uses it you remove it with the Docker CLI.
- If something can't be removed, for example a network another stack uses, the stack is kept and you can delete it again.
- When the cluster can't be reached, the stack can't be deleted. When the cluster was deleted in Dockmesh, only the stack's files are removed.

Deleting needs Stacks: Manage (`stacks.delete`) on the stack on the cluster.

## Adopting a stack deployed with `docker stack deploy`

The cluster page's **Stacks** tab marks stacks deployed with `docker stack deploy` as **External**. **Adopt** reads such a stack through a verified manager and shows the compose file Dockmesh would keep for it before anything is written:

- **The file.** Services, images (without the digest), commands, labels, healthchecks, ports, replicas and mode, restart policy, placement, resources, update and rollback config, mounts, networks, and references to secrets and configs. Container options such as user, capabilities and DNS are carried over too. Environment values and volume, network and logging driver options go to the stack's environment file, which is stored encrypted unless `DOCKMESH_SECRETS_ENCRYPT_ENV=false`; the preview shows only the variable names. Commands, labels and healthchecks stay in the compose file, which everyone with Stacks: View on the stack can read.
- **What the next deploy would change.** Per service, the spec fields in which a deploy from this file differs from what runs. Settings the file can't hold are listed under **Not carried over**; a deploy from Dockmesh would drop them.
- **Networks stay.** Networks the CLI created for the stack are used as external networks. Dockmesh never changes or removes them, also not when pruning.
- **Refused.** A stack whose file Dockmesh would refuse to deploy ([What a Swarm deploy refuses](#what-a-swarm-deploy-refuses)) can't be adopted.

**Adopt as Dockmesh stack** confirms exactly that preview; if a service changed on the cluster since, it asks for a new preview. Each service gets the `dockmesh.spec-hash` label in a label-only update: no task is replaced and nothing is redeployed. Then the stack's files are written and the stack is recorded on the cluster. If not every service could be labelled, no stack is created and adopting again is safe. Adopting needs Stacks: Manage (`stacks.adopt`) and `containers.env` on the stack on the cluster, and a name no Dockmesh stack uses, of 2 to 63 lower-case letters, digits and dashes.

## Backups

Cluster backup jobs back up a Swarm stack's volumes on every node that holds them, run hooks in the service's tasks, can stop the stack's services for the run, and restore per volume and node ([Swarm clusters](../operations/backups.md#swarm-clusters)).

## Not supported yet

Dockmesh can't do these on a cluster:

- Scale services automatically; the auto-scaler works on hosts only.
- Add, promote, demote or remove managers; use the Docker CLI.
- Stop a stack; scale its services to 0 instead.
- Show a stack's logs and deploy history on the stack page, or roll back to an earlier deploy.
- Deploy a stack automatically from git: the files sync, the deploy is refused.
- Scale global services (one task per node) or job services (they run until done).
- Migrate or drain Swarm stacks. Migration refuses a stack whose containers on the source are Swarm tasks, and on a Swarm node also a stack with no running container there ([Migration and drain](./migration-and-drain.md#which-stacks-can-be-migrated)).

Kubernetes is not supported.

## Permissions

A role can be assigned on a cluster (scope type `cluster`). It covers the cluster itself:

- the node list and the drain preview with Hosts: View; the preview names services and volumes only with Stacks: View as well;
- setting a node to active, pause or drain with Hosts: Manage (`hosts.update`);
- adding a host as a worker with `clusters.nodes`, which only Hosts: Manage on everything grants, and Hosts: Manage on that host; removing a worker and rotating the join tokens with `clusters.nodes`; the remove preview with Hosts: View;
- services and tasks with Stacks: View;
- secrets and configs with Swarm secrets & configs: View (`secrets.view`, `configs.view`), the services that use them with Stacks: View as well, and a config's content with the extra **Read Swarm config contents** (`configs.read`); a role on a node's host grants none of them;
- creating, rotating, pushing, copying and deleting secrets and configs on the cluster page with Swarm secrets & configs: Manage (`secrets.manage`, `configs.manage`); copying needs it on the target cluster as well;
- overlay networks with Networks: View, creating and removing them with Networks: Manage (`networks.create`, `networks.delete`); a role on a node's host grants neither;
- the topology with Networks: View and Stacks: View;
- service logs with `containers.logs` (Containers: View or Stacks: View);
- the stack volumes per node with Volumes: View and Hosts: View;
- deleting a stack on the cluster with `stacks.delete` (Stacks: Manage);
- adopting an External stack with `stacks.adopt` (Stacks: Manage) and `containers.env`, and `secrets.view` or `configs.view` on the cluster when its services use Swarm secrets or configs;
- deploying a stack that uses Swarm secrets or configs needs `secrets.view` or `configs.view` on the cluster in addition to Stacks: Deploy;
- deploying the stacks already on the cluster with Stacks: Deploy, which also checks images, scales services, resumes a paused update and keeps the running state;
- changes made outside Dockmesh with Stacks: View; the changed values, apart from replicas, only with Stacks: Deploy or `containers.env`;
- rolling back a service of a stack on the cluster with Stacks: Operate, and `secrets.view` or `configs.view` on the cluster when the previous spec uses Swarm secrets or configs that aren't the stack's own;
- backup jobs of the cluster's stacks and volumes with the Backups level ([Backups](../operations/backups.md#permissions)).

A stack that was never deployed and wasn't created for a host has no target; its first deploy to a cluster needs an assignment on everything or on the stack. One created for a host needs Stacks: Deploy on that host and on the cluster.

A deploy runs its services on any node of the Swarm, so Stacks: Deploy on a cluster reaches every node. It does not cover the hosts that are its nodes or their containers; give those a host or host tag assignment. A role on a host that is a node does not reach the cluster: such a user sees "Member of cluster X" on the host, without the cluster's state, other nodes or services. Creating and deleting clusters needs `clusters.create`, which is only granted on everything. See [Permissions](../concepts/permissions.md).

> **Warning:** A user who can open a terminal (`containers.exec`) on a node host can read the secrets of the task containers there under `/run/secrets`, just as the terminal shows a container's environment. The role editor and the assignment dialog say so for the terminal extra once a cluster exists.

## Nodes without an agent

A node needs no Dockmesh agent to appear: the manager's node list includes every node, and service logs come through the manager, so they include tasks on such nodes. A node without an agent is not a host in Dockmesh, though. It has no host page, its containers and metrics are not shown, and its volumes are not read, so the volume list leaves it out, and a backup of a volume that has data on it fails until it has an agent. The Hosts page counts these nodes on the cluster's row; the cluster page lists them with their tasks and says why their CPU and memory are missing.

## Resilience

Dockmesh reads a cluster through one manager host at a time, and only through managers whose agent proved its node identity (or the server's own host when it is a manager). While no manager is verified yet, for example right after an upgrade, it reads through the host the cluster was created from (the origin), which must be a manager with an agent; once managers are verified, an unverified origin is no longer used. When the current manager goes away, reads switch to another verified manager, which needs at least two verified managers. While a changed root CA waits to be accepted, reads stay on the origin if it is verified or no manager is, and don't fail over ([Node identity](./multi-host.md#node-identity)). While no manager can be read, the cluster shows as **Unreachable** with the node counts it last knew and when, and reading nodes, services, tasks, networks, service logs or the topology answers 503. The stack volume list still reads the node hosts directly. The Swarm itself keeps running.

A Swarm keeps working while a majority of its managers is reachable, so it survives the loss of a manager only with three or more managers. With fewer, losing a manager leaves it without quorum. The Hosts page shows that as **No quorum** while a manager Dockmesh reads through (a verified one, or the origin before any is verified) is still online, and as **Unreachable** when none is.
