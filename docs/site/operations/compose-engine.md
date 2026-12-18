---
title: Switch to the Compose engine
description: What changes when a host deploys with the Compose engine instead of Classic, how to check a host before switching, how to switch and go back, and what 0.8.0 changes.
---

From 0.7.0 Dockmesh deploys stacks with the library behind `docker compose`, the **Compose engine**. Installations that start with 0.7.0 use it on every host. Installations upgraded from an earlier version keep deploying with Dockmesh's earlier engine, now called **Classic**, until you switch a host. Nothing is switched for you in 0.7.x.

Classic is removed in 0.8.0. Until then, admins get an info notice, **Hosts on the classic compose engine**, that lists the hosts still on Classic.

The reference for both engines, including every compose field each one applies, ignores or refuses, is in [Stacks and the filesystem](../concepts/stacks.md#compose-engine).

## What changes with Compose

| | Classic | Compose |
|---|---|---|
| Compose fields | [A fixed set](../concepts/stacks.md#compose-fields-that-are-honoured); the others are ignored | Everything `docker compose` applies, except [the refused fields](#refused-fields) |
| A deploy replaces | Every container | Only containers of services that changed (**Deploy and recreate all containers** replaces all) |
| **Stop** removes | Containers | Containers and the stack's networks |
| `scale`, `deploy.replicas` | Ignored | Applied to new stacks; a stack Compose takes over keeps its counts until you choose otherwise |
| `pre_start` / `post_start` hooks, `secrets`, `configs` | Ignored | Run and mounted, also on scale and on replica-by-replica updates |

Names, networks, named volumes, the data in them and the containers' environment stay the same. Settings that Classic ignored start to apply, which is the part to look at before you switch (see [Settings that start to apply](#settings-that-start-to-apply)).

## Check before switching

On a host that deploys with Classic, the host's page, **Maintenance** tab, has **Check before switching**. It lists every stack of that host that you may see, with:

| Column | Meaning |
|---|---|
| **Containers** | **Classic, replaced once**: the first deploy with Compose replaces each container once. **Adopted**: Compose created them already. **Not running**: the next deploy creates them. |
| **Refused (deploy fails)** | Fields the Compose engine refuses. Fix them before you switch, or that stack's deploys fail. Hover for the reason. |
| **Settings that start to apply** | Fields Classic ignored that Compose applies, per service, for example `mem_limit`, `security_opt`, `devices`, `logging`. |
| **Replicas kept** | Services whose file asks for another number of containers than run now. The running number stays; see [Replicas](#replicas). |
| **.env reading** | For stacks that keep the old `.env` reading: the keys that would get another value under compose's rules. Names only, never values. |

The check reads the same files a deploy would, including the active environment override and files such as `env_file`. It changes nothing, and it does not touch the host's containers. It is written to the audit log as `host.compose_engine_check`.

It needs **Hosts: View** on the host, and lists only stacks you may view there. The `.env` keys and the reason a stack could not be checked are shown only to users who may deploy the stack or hold the **See environment values** extra on it, because a load error can quote a value.

The same check from the command line, as a table or with `-o json`:

```bash
dmctl hosts engine-check <host-id>      # or: dmctl --host <host-id> hosts engine-check
```

and through the API: `GET /api/v1/hosts/{id}/compose-engine/check`.

## Switch a host

1. If the host runs an agent, upgrade the agent to the server's version first (**Hosts**, the host's menu, **Upgrade agent**). An older agent always deploys with Classic, and the host's page says so.
2. Run **Check before switching** and fix every refused field.
3. Choose **Compose** under **Compose engine** on the host's **Maintenance** tab and save. This needs **Hosts: Manage** on the host and is written to the audit log as `host.compose_engine`.

Nothing happens to running containers until each stack's next deploy. Until then the stack page says **Not adopted by the Compose engine yet**. Deploy the stacks one by one when it suits you: the first deploy replaces each container once and keeps names, networks, volumes and the number of replicas. Later deploys replace only what changed.

### Settings that start to apply

The first deploy of a stack after the switch lists the settings that start to apply and asks before anything changes. A container can then hit a memory limit it never had, lose a capability through `security_opt`, or log to another driver. A git auto-deploy can't ask: it goes ahead and raises a notice with the list for everyone who may deploy the stack.

With Compose, fields such as `devices`, `pid: host` or `gpus` work. Someone who may deploy a stack could already mount any host directory or run a container `privileged`, so this is no new boundary, but give **Stacks: Deploy** only to people you would give a root shell on the host (see [Permissions](../concepts/permissions.md)).

### Replicas

A stack Compose takes over keeps the number of containers each service runs, also when its file sets `scale` or `deploy.replicas`. **Follow the file** on the stack page lets the file decide from the next deploy on; see [Scaling](../features/scaling.md). Stacks created after the switch follow the file from the start.

### The .env reading

How `.env` is read does not depend on the engine. Since 0.7.0, new stacks read `.env` like `docker compose`: quotes, comments, escapes and `${VAR}` in values. Stacks that existed before the upgrade and whose `.env` would read differently were marked once at the first start and keep the old reading, where everything after the first `=` counts literally. The mark is stored; it is never guessed from the file again.

Such a stack shows the keys that would get another value and a **Use compose's reading** button. Check databases and apps set up with the old value first: `PASSWORD="secret"` used to be `"secret"` with the quotes. Details are in [Environment variables](../features/environment-variables.md#how-env-is-read).

### Files in the stack folder

With both engines, `env_file:`, `label_file:`, `include:` and `extends.file` may name files inside the stack folder, on the server's host and on agent hosts. Dockmesh records their checksums like those of `compose.yaml`, and a file nobody confirmed yet, or one that changed outside Dockmesh, makes the deploy ask first. See [Other files next to compose.yaml](../concepts/stacks.md#other-files-next-to-composeyaml).

### Projects started with docker compose

A project started with `docker compose up` on a host can be adopted as a stack. Dockmesh reads its compose file, override files, referenced files and, if you tick it, its `.env` from the project's folder; see [Adopting a running project](../features/stacks.md#adopting-a-running-project). Its containers are taken over by the first deploy, as above.

### Refused fields

The Compose engine refuses these fields before anything changes: `build`, `provider`, `models`, `use_api_socket`, `security_opt: seccomp=<file>` and the labels `docker compose` uses to mark its own containers. Most of them would make Dockmesh run programs on the host, read its files or hand out its registry credentials; `build` needs an image builder. Build the image elsewhere and push it to a registry. The full table with the reason for each is in [Stacks and the filesystem](../concepts/stacks.md#compose-fields-the-compose-engine-refuses).

## Going back

**To Classic, on the same version.** Choose **Classic** on the host's **Maintenance** tab. Running containers stay; the next deploy of each stack replaces every container, as Classic always does, with the same names, volumes and data.

**To the previous release.** Follow [Rolling back](./upgrade.md#rolling-back): the previous binary together with the database snapshot from before the upgrade. Agents keep their newer version. The previous release deploys with Classic only. Stacks that Compose took over keep running untouched by the rollback; the first deploy with the previous release replaces each of their containers once, and names, networks, volumes, data and environment stay. Upgrading again later works as the first time: the hosts are on Classic again until you switch them.

## Troubleshooting

**The host still deploys with Classic after the switch.** The host's page says why: the agent is offline, or older than the server. Upgrade the agent.

**A deploy fails with "… is not supported".** The stack uses a [refused field](#refused-fields). Remove it, or switch the host back to Classic until you have.

**A container stops or restarts after the first deploy with Compose.** A setting that Classic ignored now applies, often a memory limit or `security_opt`. The deploy listed it before it went ahead; change the value in `compose.yaml` and deploy again.

**An app rejects its password after switching the `.env` reading.** The value now reads without quotes or comments. Set the value the app was set up with, or switch the stack back: `POST /api/v1/stacks/{name}/env-reading` with `{"reading": "legacy"}`.

**A deploy stopped halfway.** The stack page shows **The last … didn't finish**, with **Finish** and **Roll back**. See [Deploys that didn't finish](../concepts/stacks.md#deploys-that-didnt-finish).

**`docker compose up` on the host scales a service back.** The CLI follows the file. Leave the stack to Dockmesh, or use **Follow the file** so both agree.

## What 0.8.0 changes

0.8.0 removes the Classic engine, and with it the code that lets Compose take over containers Classic created. Hosts still on Classic are switched to Compose by that upgrade. Before it, run **Check before switching** on each host the notice lists, and deploy each stack once with Compose, so every stack has been taken over and checked by you rather than by the upgrade.

## Upgrade notes of 0.7.0 about the engine

- Existing hosts keep deploying with Classic. Switch a host when you are ready and upgrade its agent first.
- Stacks whose `.env` reads differently under compose's rules keep the old reading until someone switches; global variables only fill in `${VAR}`.
- Stacks that Compose takes over keep the number of containers each service runs; **Follow the file** lets them use `scale` and `deploy.replicas`.
- Admins get an info notice that lists the hosts still on Classic. It goes away once every host deploys with Compose.
