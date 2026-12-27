---
title: Volumes
description: List and inspect Docker volumes, browse their files read-only, and create, remove or prune them.
---

The **Volumes** tab on the **Resources** page lists the Docker volumes on the host selected in the host switcher, or on every host with **All hosts**. Bind mounts are not volumes and do not appear here; you see them on the container page under **Mounts**.

## The list

The summary row counts volumes (and how many come from stacks), orphaned volumes (no container attached), anonymous volumes and drivers in use.

| Column | Shows |
|---|---|
| Name | Volume name, with the owning stack for volumes created by a Compose project or a Swarm stack (**Swarm stack**) and an **anon** tag for auto-named ones |
| Driver | Usually `local` |
| Mountpoint | Path on the host |
| Used by | Number of containers that mount the volume, or **Orphan** |
| Created | Creation date |
| Host | Shown with **All hosts** |

Filter with the search box and the buttons **all**, **in use**, **orphan**, **anon** and **compose** (created by a Compose project). Hosts that could not be reached are named above the list.

Volume sizes are not shown; Docker only reports them through a per-volume `du`.

Users whose assignment is limited to a stack see the volumes of that stack's Compose project.

## Volume details

Click a volume to open its page. **Overview** shows driver, mountpoint, scope, creation time, labels and options; **Containers** lists the containers that mount it, with the mount path and mode; **Files** is the volume browser. **Delete volume** in the header removes the volume (see [Removing and pruning](#removing-and-pruning)).

## Browsing files

The **Files** tab shows the volume's content as a read-only file tree. Click a folder to open it, click a file to preview it. Text files up to 1 MiB are shown inline; of larger files only the first 1 MiB is shown, and binary files are not displayed. **Download** saves the whole file, also files over 1 MiB and binary files. On an agent host this needs the agent version that ships with this server.

You cannot upload, edit or delete files here. To change data in a volume, open a terminal in a container that mounts it, or use the container's **Files** tab (see [Containers](./containers.md)).

Dockmesh reads the volume's mountpoint directly when it may. Docker volume directories are usually readable by root only; when access is denied, Dockmesh starts a short-lived helper container from `alpine:3.24` (pinned by digest) with the volume mounted read-only and reads through that. Agents do the same on their hosts.

Every path stays inside the volume. A requested path that would leave the volume is refused, and so is a symbolic link that points outside it, both when Dockmesh reads directly and through the helper. Symbolic links show up in the listing but are not followed out of the volume.

Every directory listing and every file read is written to the audit log with the path and the host.

Dockmesh's own volumes can only be browsed, removed, backed up, migrated and restored into by an admin. These are `dockmesh-caddy-data` (the proxy's ACME account and TLS private keys), `dockmesh-caddy-config` (the proxy's full config with its credentials), `dockmesh-agent` (an agent's client certificate) and every volume that a Dockmesh container on the host mounts, for example the data volume of a server that runs in a container. The archives of such backups are for admins as well. While Dockmesh can't list a host's containers, it refuses these actions on that host's volumes to everyone but admins.

The same goes for other containers that mount one of these volumes, by its name, by its directory on the host or with `volumes_from`:

- Only an admin can open their files or a terminal in them, and a backup or migration hook runs in one only if an admin set it up.
- Only an admin can save, deploy, scale, adopt, recover or migrate a stack that mounts such a volume, also as an `external` volume, from a template or in a Swarm service. The answer names the volume: remove the mount from the stack, or ask an admin to deploy it.
- While a host can't be asked for its volumes, for example because it is offline, only an admin can create a stack from Git for it, or save a stack for it that mounts a host path or a volume from outside the stack.
- Containers that run already are left alone. Restarts, image updates and the auto-scaler go on for a stack an admin deployed. A [git auto-deploy](./git-sources.md#auto-deploy) goes on if an admin was the last to deploy the stack by hand and its containers mount the volume already.

A mount of a directory above Docker's volumes, such as `/` or `/var/lib/docker`, reaches every volume of the host and is not checked. Give the right to deploy stacks only to people you would trust with root on the host.

A backup job over such a volume runs only if an admin saved it last. Otherwise the run fails and admins get a notice; if the job is wanted, an admin opens it and saves it.

## Creating a volume

**Create volume** asks for a **Name**, a **Driver** (default `local`) and, with several hosts, a **Host**, and creates the volume on that host. An agent older than the server can't create or delete volumes and answers with a hint to update it. Stacks normally create their volumes on deploy, so you rarely need this.

## Restoring data into a volume

The volume pages have no restore action. Restore a volume or stack backup from **Backups** instead: the restore dialog asks for the volume (or stack), the host, and whether to **Replace** the volume's contents or **Merge** into them. See [Backups](../operations/backups.md#restore).

## Data from before 0.6.2

Up to 0.6.1, every redeploy of a stack gave its containers new, empty anonymous volumes. If a service such as a database had no named volume, its earlier data is still in an unused anonymous volume until someone prunes it. Dockmesh doesn't mount that volume again by itself.

1. Don't use **Prune anonymous**, **System cleanup…** or `docker volume prune` on that host until you have the data.
2. On the **Volumes** page, choose the host and the filter **orphan** or **anon**. The names are 64 random characters and don't say which stack they belonged to, so compare the creation time and look into the **Files** tab.
3. Back up what the stack holds now if you need it; step 5 replaces it.
4. Give the path a named volume in `compose.yaml`, for example `db-data:/var/lib/postgresql/data` with `db-data:` under the top-level `volumes:`. Deploy once, so that the volume exists, then **Stop** the stack.
5. On the host, copy the old volume into the new one, which is called `<stack>_db-data`. The copy empties the new volume first, so it only runs when `docker volume inspect` finds the old one; with a mistyped name Docker would copy from a new, empty volume:

   ```bash
   docker volume inspect <old volume> && \
   docker run --rm -v <old volume>:/from:ro -v <stack>_db-data:/to alpine \
     sh -c 'find /to -mindepth 1 -delete && cp -a /from/. /to/'
   ```

6. Deploy the stack and check the data before you remove the old volume.

## Removing and pruning

| Action | Effect |
|---|---|
| Delete (row, detail page or several selected rows) | Force-removes the volume. Docker still refuses while a container uses it. The data is gone. |
| **Prune anonymous** | Removes anonymous volumes no container uses. Named volumes, also unused ones, and Dockmesh's own volumes are kept. The button shows how many would be removed. |
| **System cleanup…** | Prunes dangling images, unused anonymous volumes and unused networks together. |

Creating and deleting act on the volume's host. **Prune anonymous** and **System cleanup…** act on the selected host; under **All hosts** they run on every reachable host in view, one after the other. An agent that is older than the server refuses these actions until you update it from the **Hosts** page.

There is no undo. Take a backup of volumes whose data matters first; see [Backups](../operations/backups.md). Stack migration copies a stack's named volumes to the target host; see [Migration and drain](./migration-and-drain.md).

## Permissions

| Action | Needs |
|---|---|
| List and inspect | **Images, volumes, networks & registries**: View |
| Create and delete | **Images, volumes, networks & registries**: Manage on an assignment that covers the volume's host |
| Prune | **Images, volumes, networks & registries**: Manage on an assignment that covers the host being pruned |
| Browse and read files | The extra **Browse and read files in containers and volumes** on an assignment that covers the volume's host (everything, the host or one of its tags); an assignment on a single stack is not enough |

See [Permissions](../concepts/permissions.md).
