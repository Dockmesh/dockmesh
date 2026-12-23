---
title: Image updates
description: How Dockmesh detects newer images on every host and Swarm cluster, the minimum age before an update is announced, newer version tags, the Updates page, single and batch updates, and rollback.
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
- Images **pinned by digest** (`postgres:17@sha256:…` in the compose file) always run that exact image, so there is nothing to compare: no registry is asked and the **Updates** page counts them as "pinned by digest, no update check" for the host or cluster. The same goes for a Swarm stack whose file names the digest; when the file names only a tag, the service is checked as usual, although a deploy pins it. Services read through an agent older than this version are checked by their tag.
- Results are stored per host and image in the database, so a restart neither forgets them nor announces the same update again. The same tag can be current on one host and outdated on another.
- An **offline host** keeps its last results, marked **stale**; so does a host or cluster that can't be read, with the reason. Once its agent connects again, the host is checked within a few seconds instead of at the next scheduled check. A failed lookup never fails a list.

When a check finds a newer image for a tag, Dockmesh posts one `image.update` bell notification per image, however many hosts run it, once per new upstream digest, after the [minimum age](#minimum-age) if one is set (hosts that reach it at different times are notified separately). It reaches users with `images.view` on at least one of those hosts or clusters and names neither the hosts nor their number; the **Updates** page shows where the image runs. The update also shows up as information under **Needs attention** (see [Monitoring](./monitoring.md#needs-attention)). The containers list marks the image with **update**.

## Minimum age

You can hold back announcements of new images for a while, so a broken release has time to be noticed and replaced upstream before you are told about it. Set the days under **Settings → Updates → Minimum age of image updates**, or with the `image_update_min_age_days` setting (0 to 365). The setup wizard of a new install suggests 3 days; existing installs keep 0, which announces at once as before.

- The age counts from when Dockmesh **first saw** the new image: the first check that found the new digest (or the newer tag, below) on any host. It does not use the image's build date, which many images set to a fixed or meaningless value. A host that starts running the image later counts from the same time. A digest that only a host's own daemon could look up (below) counts for that host alone.
- While an update waits it is not announced: no bell notification, nothing under **Needs attention**, no **update** mark in the containers list and no row under **Apps**. The **Updates** page lists it under **Waiting updates and newer versions** with the time it will be announced. You can still update the container from its **Updates** tab in the meantime.
- Once the age is reached it is announced as usual, within about ten minutes, without waiting for the next check.
- After a fresh install, and for every image the first check finds outdated, the first announcement comes only after the wait, even if the image was published long before.
- An update that was already announced stays announced when you set or raise the minimum age. Registries publish no "security update" flag, so security fixes wait like any other update.

A container overrides the global value with the label `dev.dockmesh.update.min-age`, in whole days (`"0"` announces at once):

```yaml
services:
  db:
    image: postgres:16
    labels:
      dev.dockmesh.update.min-age: "7"
```

When several containers on one host run the same image, possibly in different stacks, the shortest wait applies (an unlabelled container counts with the global value), so a label can make an announcement come sooner but never hide it from the other containers. A label can therefore also shorten the global wait for other stacks on that host that run the same image. Swarm services use the global value. Hosts that reach the age at different times each get their notification when they do. A `min-age` label with an invalid value is ignored and listed on the **Updates** page.

## Newer versions of pinned tags

A container that runs a pinned version tag such as `nginx:1.27.3` only gets a new digest when that exact tag is rebuilt. To also be told about newer versions (`1.27.4`, `1.28.0`), add the label `dev.dockmesh.update.semver` with the level to watch:

| Value | Reports |
|---|---|
| `patch` | newer versions with the same major and minor number (`1.27.3` → `1.27.4`) |
| `minor` | newer versions with the same major number (`1.27.3` → `1.28.0`) |
| `major` | any newer version (`1.27.3` → `2.0.0`) |

```yaml
services:
  web:
    image: nginx:1.27.3-alpine
    labels:
      dev.dockmesh.update.semver: minor
      dev.dockmesh.update.semver.exclude: "^1\\.29\\."
```

- Only tags of the same shape count: the same `v` prefix, the same number of version parts and the same suffix. `1.27.3-alpine` is compared with other `-alpine` tags; pre-releases like `1.28.0-rc1` have a different suffix and are never offered.
- `dev.dockmesh.update.semver.include` and `dev.dockmesh.update.semver.exclude` take a regular expression (Go syntax, up to 256 characters) a tag must match or must not match. An invalid level or pattern turns newer-version watching off for that container and is listed on the **Updates** page. When several containers on a host run the same image, the first one that opts in sets the rules.
- The **Updates** page shows the highest newer tag under **Waiting updates and newer versions**. Each new tag raises one bell notification per image, after the minimum age. It is shown only: Dockmesh never changes the tag; edit it in the compose file and deploy.
- The tag list is read with the registry's tag list API, once per repository and credential in each check, which is no pull; at most 10,000 tags of a repository and 50 repositories per check are read, the others keep their last answer until a later check. The server must reach the registry itself; images looked up through a host's daemon get no newer versions.
- Labels starting with `dockmesh.` are reserved for Dockmesh (except the two [tunnel labels](./reverse-proxy.md#containers-on-agent-hosts)), so these labels use the reverse-DNS form `dev.dockmesh.…`.

The results are available from `GET /api/v1/images/update-checks` (every host and cluster in your scope, with the state of each host's last check) and `GET /api/v1/images/updates?host=<id>` (one host, keyed by image). `POST /api/v1/images/update-checks` with an optional `{"host_id": "…"}` checks again now; it needs `images.view` and `containers.update` and starts at most once a minute per host, and per user for a check of everything (once for all users without a scope), otherwise it answers `429` with `Retry-After`.

## The Updates page

**Updates** in the sidebar has these parts:

- **Apps**: the containers on every host that run an older image than the registry has, with host, stack, the digests and when it was checked, plus the containers updated recently. Containers on agent hosts can't be updated from here.
- **Swarm services**: the images of Swarm services with a newer digest, with cluster and services. Update them from the stack ([Image updates of Swarm services](./swarm.md#image-updates-of-swarm-services)).
- **Waiting updates and newer versions**: updates still younger than the [minimum age](#minimum-age), with the time they will be announced, and [newer version tags](#newer-versions-of-pinned-tags).
- **Checks per host**: every host and cluster with its last check, how many images it runs and how many have an update, and why a host, cluster or image could not be checked. An offline host stays listed; a deleted host or cluster goes from the page at once, with its stored checks.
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

**Stack containers.** A container of a Dockmesh stack is rebuilt from the stack's `compose.yaml`, together with the other replicas of its service, one at a time. If one replica fails, the ones already moved are put back on the old image. On a host with the Compose engine each replica is replaced by Docker Compose, so services with hooks and secrets or configs without a `file:` can be updated too. The new image is recorded in the stack's deploy history. Because this applies the stack's current `compose.yaml`, it also needs `stacks.deploy` on the stack. A stack without a recorded host, for example one that was adopted before 0.6.2 and not deployed since, refuses the update until you deploy it once (see [Stacks without a recorded host](../concepts/stacks.md#stacks-without-a-recorded-host)). When stack files, or files the compose file reads such as an `env_file`, were changed outside Dockmesh, the update is refused like a deploy (HTTP 409, code `modified_outside`) until the files are confirmed: review them and deploy the stack, or repeat the API request with `?confirm_external=<confirm_token>` from the 409 answer. The `depends_on` conditions of the service are checked first; afterwards, containers that share its network are recreated and services that depend on it with `restart: true` are restarted (see [Start order and depends_on](../concepts/stacks.md#start-order-and-depends_on)).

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
| **Check now** | `images.view` and `containers.update` (Stacks: Operate or Containers: Operate) on the host, as the built-in Deployer and Operator roles have; without a host, every host in your scope |
| Update, update several, roll back, see the update history | `containers.upgrade` on the container's host and stack |
| Update or roll back a stack container | also `stacks.deploy` on the stack |

Dockmesh's own containers (the reverse proxy, agents, helpers) can only be updated by an admin. Each update is audited as `container.update`, each rollback as `container.rollback`.

The API equivalents are `POST /api/v1/containers/{id}/update`, `POST /api/v1/containers/{id}/rollback` with a `history_id`, `GET /api/v1/containers/{id}/update-info` (the preview) and `GET /api/v1/containers/{id}/update-history`.

See also [Containers](./containers.md) and [Stacks](./stacks.md).
