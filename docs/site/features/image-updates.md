---
title: Image updates
description: How Dockmesh detects newer images on every host and Swarm cluster, the Updates page, single and batch updates, and rollback.
---

Dockmesh checks whether the images running on your hosts and Swarm clusters have a newer version in their registry. On the server host you can update one container or several at once, follow each update live, and roll back to the previous image.

Update checks cover every host: the server host, agent hosts and the services of Swarm clusters. Updating a container in place runs on the server host only; containers on agent hosts are listed with their update, but their container page has no **Updates** tab. To move a stack on an agent host to a newer image, pull and redeploy the stack.

## Detection

- Every 30 minutes (with a little random spread), the Dockmesh server reads the running containers and images of every online host and the services of every Swarm cluster, and compares the digest each one runs with the registry's current digest for the same tag.
- The server asks each registry itself, once per image and credential, however many hosts run the image. It sends `HEAD` requests, which Docker Hub does not count against its pull limit; a lookup through a host's daemon (below) reads the manifest and counts as a pull.
- **Multi-arch images** are compared by the manifest of the host's platform (for example `linux/arm/v7`): a tag rebuilt only for other architectures is no update for that host. Only when a host's platform isn't listed in the image index is the digest of the whole index compared. Swarm services are pinned to the index digest and are compared that way.
- **Registry limits:** at most three requests run against one registry at a time, each after a short random delay. When a registry answers `429 Too Many Requests`, Dockmesh sends it nothing until its `Retry-After` has passed, or for 5 minutes, doubling up to an hour when it names no time. The affected images keep their last result and show the error; no notification is raised for it.
- **Registries only a host reaches:** when the server can't connect to a registry at all (for example a registry on a host's LAN, or one the hosts reach over plain HTTP as an insecure registry), the host's own Docker daemon looks the digest up, with the credentials the server sends for that request. Agents older than this version can't do that; their images show "the server can't reach the registry and the agent is too old to look it up".
- Private registries are queried with the matching credentials from [Registries](./registries.md), matched per host by the registry's host tags. Credentials are never returned by the API or written to the log.
- Images built or loaded locally have no registry digest and show "no registry digest (image built or loaded locally)" instead of a result.
- Results are stored per host and image in the database, so a restart neither forgets them nor announces the same update again. The same tag can be current on one host and outdated on another.
- An **offline host** keeps its last results, marked **stale**; so does a host or cluster that can't be read, with the reason. A failed lookup never fails a list.

When a check finds a newer image for a tag, Dockmesh posts one `image.update` bell notification per image, however many hosts run it, once per new upstream digest. It reaches users with `images.view` on at least one of those hosts or clusters and names neither the hosts nor their number; the **Updates** page shows where the image runs. The update also shows up as information under **Needs attention** (see [Monitoring](./monitoring.md#needs-attention)). The containers list marks the image with **update**.

The results are available from `GET /api/v1/images/update-checks` (every host and cluster in your scope, with the state of each host's last check) and `GET /api/v1/images/updates?host=<id>` (one host, keyed by image). `POST /api/v1/images/update-checks` with an optional `{"host_id": "…"}` checks again now; it needs `images.create` and starts at most once a minute per host, and per user for a check of everything (once for all users without a scope), otherwise it answers `429` with `Retry-After`.

## The Updates page

**Updates** in the sidebar has two parts:

- **Apps**: the containers on every host that run an older image than the registry has, with host, stack, the digests and when it was checked, plus the containers updated recently. Containers on agent hosts can't be updated from here.
- **Swarm services**: the images of Swarm services with a newer digest, with cluster and services. Update them from the stack ([Image updates of Swarm services](./swarm.md#image-updates-of-swarm-services)).
- **Checks per host**: every host and cluster with its last check, how many images it runs and how many have an update, and why a host, cluster or image could not be checked.
- **System**: the Dockmesh server version, the Caddy version of the [reverse proxy](./reverse-proxy.md#caddy-version) (the version Dockmesh is tested with) and the agent versions, which follow the agent upgrade policy.

**Check now** at the top checks every host and cluster you can see again; the button on a host's row checks only that host.

Click **Update** on a row, or select several rows and click **Update selected**. Selected updates are queued and run one after another on the server, each as its own operation; you can leave the page while they run. The API for several containers is `POST /api/v1/containers/updates` with `{"container_ids": ["…"]}` (up to 100), which returns `202` with the queued operations. Every container is checked like a single update first, and each one is authorised again when its turn comes.

## Update a single container

1. Open the container and switch to the **Updates** tab.
2. Dockmesh shows a preview. For Docker Hub images this includes the remote tag's push time, size and, where available, the latest GitHub release. Other registries show less.
3. Click **Pull & restart** and confirm.

The update runs as an operation with these steps, shown live with its log in the operations indicator (see [Monitoring](./monitoring.md#running-operations)):

1. **Pull image**: pulls the tag again, with credentials from [Registries](./registries.md) if any match. If the pulled image is identical to the running one, the other steps are skipped.
2. **Keep current image for rollback**: tags the old image as `<repo>:<tag>-rollback-<timestamp>`.
3. **Replace container and wait until it runs**: the old container is renamed aside and stopped, the new one is created under the original name, and the old one is removed only once the new one runs and, if it has a healthcheck, passes it. If the new one fails, it is removed and the old one is put back. Named, anonymous and bind-mounted volumes are carried over.

The update keeps running if you close the page. It can be cancelled while it pulls; after that the swap isn't interrupted.

**Stack containers.** A container of a Dockmesh stack is rebuilt from the stack's `compose.yaml`, together with the other replicas of its service, one at a time. If one replica fails, the ones already moved are put back on the old image. On a host with the Compose engine each replica is replaced by Docker Compose, so services with hooks and secrets or configs without a `file:` can be updated too. The new image is recorded in the stack's deploy history. Because this applies the stack's current `compose.yaml`, it also needs `stacks.deploy` on the stack. A stack without a recorded host, for example one that was adopted before 0.6.2 and not deployed since, refuses the update until you deploy it once (see [Stacks without a recorded host](../concepts/stacks.md#stacks-without-a-recorded-host)). When stack files were changed outside Dockmesh, the update is refused like a deploy (HTTP 409, code `modified_outside`) until the files are confirmed: review them and deploy the stack, or repeat the API request with `?confirm_external=<confirm_token>` from the 409 answer. The `depends_on` conditions of the service are checked first; afterwards, containers that share its network are recreated and services that depend on it with `restart: true` are restarted (see [Start order and depends_on](../concepts/stacks.md#start-order-and-depends_on)).

**Standalone containers**, and containers of a compose project that is not a Dockmesh stack on this server, are recreated with their own configuration. Values the new image defines (environment, command, entrypoint, working directory, user, labels, healthcheck) come from the new image unless they were set on the container itself.

There's no vulnerability scan gate before the swap. Containers started with `--rm` are refused, since stopping them would delete them.

## Swarm task containers

On a host that is a Docker Swarm node, the containers Swarm runs for a service's tasks (label `com.docker.swarm.service.id`) are never updated or recreated by Dockmesh. Replacing one would make Swarm start a new task while the replaced container stays behind outside Swarm. Update the service instead.

- The update check doesn't check them as containers, so they are never marked **update** or listed under **Apps**, and their container page has no **Updates** tab.
- Their services are checked through the cluster instead and listed under **Swarm services**; they are updated on the cluster page ([Image updates of Swarm services](./swarm.md#image-updates-of-swarm-services)).
- `POST /api/v1/containers/{id}/update` and `/rollback` answer `409` with code `swarm_managed`. `POST /api/v1/containers/updates` leaves them out and returns them under `skipped`; if every container is one, it answers `409` `swarm_managed`.
- Restart is refused: Docker would bring the old container back up while Swarm already starts a replacement, so one extra copy would keep running. `POST /api/v1/containers/{id}/restart` answers `409` `swarm_managed` for them, and a bulk restart in the container list skips them and says how many.
- Use **Replace task** instead, on the container page or in the row menu of the container list. It stops the task container, and Swarm starts a new task for the service. **Stop** does the same.

Hosts that are not in a Swarm have no such containers, so nothing changes there.

## Roll back

The **Rollback timeline** on the **Updates** tab lists earlier updates. Use **Roll back to this image** on an entry to recreate the container from that entry's rollback tag, the same way as an update. A rollback only accepts history entries of the container it is called for.

After each successful update, only the newest three rollback tags per image tag are kept. Set `DOCKMESH_UPDATE_ROLLBACK_KEEP` in the server environment to keep a different number. Only tags the updater created are removed; an image a container still uses stays.

## Permissions

| Action | Permission |
|---|---|
| See available updates | `images.view` on the host or cluster (the **Apps** list also needs `containers.view`) |
| **Check now** | `images.create` on the host; without a host, every host in your scope |
| Update, update several, roll back, see the update history | `containers.upgrade` on the container's host and stack |
| Update or roll back a stack container | also `stacks.deploy` on the stack |

Dockmesh's own containers (the reverse proxy, agents, helpers) can only be updated by an admin. Each update is audited as `container.update`, each rollback as `container.rollback`.

The API equivalents are `POST /api/v1/containers/{id}/update`, `POST /api/v1/containers/{id}/rollback` with a `history_id`, `GET /api/v1/containers/{id}/update-info` (the preview) and `GET /api/v1/containers/{id}/update-history`.

See also [Containers](./containers.md) and [Stacks](./stacks.md).
