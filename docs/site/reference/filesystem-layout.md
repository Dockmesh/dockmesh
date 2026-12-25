---
title: Filesystem layout
description: Where the Dockmesh server, the agent and the installers put the database, keys, stacks and binaries.
---

Dockmesh keeps stack definitions as files and runtime state in one SQLite database. This page lists every path it uses, so you know what to back up, what to protect and what is safe to delete. All server paths come from environment variables, see [Environment variables](./environment-variables.md#paths).

## Server data root

`install.sh` and `dockmesh setup apply` create the same layout under the data root (`DOCKMESH_DATA_DIR`). The default is `/var/lib/dockmesh` on Linux and `/usr/local/var/dockmesh` on macOS; `install.sh` reuses the data root of an earlier install when it finds its `dockmesh.env`. On Linux the config moves to `/etc/dockmesh/dockmesh.env` (root:dockmesh, 0640) on the first installer upgrade; the old place then holds a symlink to it.

```text
/var/lib/dockmesh/
├── dockmesh.env                 environment file loaded by the service (0600), or a symlink to /etc/dockmesh/dockmesh.env
├── data/                        data directory = directory of DOCKMESH_DB_PATH
│   ├── dockmesh.db              SQLite database (+ -wal, -shm while running)
│   ├── dockmesh.db.pre-migrate-<time>.bak   database snapshot taken before migrations (newest 3)
│   ├── dockmesh.db.pre-update.bak           database snapshot taken before the last update
│   ├── secrets.env              DOCKMESH_JWT_SECRET=<hex> (0600)
│   ├── secrets.age-key          age identity for .env.age, encrypted DB fields and backups (0400)
│   ├── secrets.age-key.history  previous keys, after a key rotation (0400)
│   ├── audit-genesis.sha256     genesis hash of the audit chain (0400)
│   ├── audit-chain.key          key that signs audit entries (0400)
│   ├── agents-ca.crt            agent CA certificate
│   ├── agents-ca.key            agent CA private key (0400)
│   ├── agents-server.crt        certificate of the :8443 agent listener
│   ├── agents-server.key        its private key
│   ├── ui-server.crt, .key      Dockmesh's own certificate for the web UI (TLS mode internal)
│   ├── *.old                    previous CA and server cert, after `dockmesh ca rotate`
│   ├── git-cache/<stack>/       clones of Git-backed stacks
│   ├── backups/                 default directory of local backup targets
│   ├── backup-spool/            temporary copies during restores, stack and system backups and WebDAV uploads (0700)
│   ├── caddy-admin/             socket of the proxy's admin API (0700)
│   ├── proxy-secrets/           DNS provider credentials and uploaded certificates with their keys as files, mounted read-only into the proxy (0700; only with either)
│   ├── grype-db/                vulnerability database of the scanner
│   ├── scan-tmp/                image archives while they are scanned
│   ├── .restore-staged/         a system restore waiting for the next start
│   └── .pre-restore/<time>/     data files replaced by a system restore
├── audit-archive/               default folder of archived audit entries
├── update/                      release files for the root updater
├── stacks/                      DOCKMESH_STACKS_ROOT
│   └── <stack>/
└── stacks.pre-restore-<time>/   stacks replaced by a system restore
```

A system backup holds the data directory and the stacks directory. It leaves out `backups/`, `.restore-staged/`, `.pre-restore/`, `backup-spool/`, `caddy-admin/`, `proxy-secrets/` (written again from the database at start), `grype-db/`, `scan-tmp/` and the database snapshots; `audit-archive/`, `update/` and `dockmesh.env` sit outside the data directory and are not in it either, so copy the audit archive yourself if you keep one there. Files that `DOCKMESH_SECRETS_PATH`, `DOCKMESH_SECRETS_KEY_PATH` or `DOCKMESH_AUDIT_GENESIS_PATH` move out of the data directory are not in a system backup.

What each file is for:

| File | Contains | If lost |
|---|---|---|
| `dockmesh.db` | Users, roles and assignments, sessions, hosts, deployments and history, backup jobs and targets, alert rules, settings, audit log, SSO providers, registries, API tokens, operations | Everything except stack files is gone |
| `dockmesh.db.pre-migrate-*.bak` | The database as it was before the last upgrades migrated it; see [Upgrade](../operations/upgrade.md#what-happens-on-the-first-start) | Nothing; you only lose that rollback point |
| `secrets.env` | JWT signing secret | All sessions end; users sign in again |
| `secrets.age-key` | Key for `.env.age` files, for encrypted DB fields (OIDC and OAuth2 client secrets, the LDAP bind password, registry passwords, Git credentials, backup target credentials, secret global variables) and for encrypted backups | Encrypted data cannot be recovered |
| `agents-ca.key` | Root of trust for agent mTLS | Every agent must re-enroll |
| `audit-genesis.sha256` | Anchor of the audit hash chain | The chain cannot be checked against its start |
| `audit-chain.key` | Key that signs audit entries | The chain shows as broken at the first entry signed with it |

Keep `secrets.age-key` somewhere outside the server as well: it is the only way to read encrypted backups. Copy the file, or download it under **Settings** → **Encryption key** → **Download key backup** (permission `backups.key_export`, the API is `GET /api/v1/system/backup-key/export`). See [Backups](../operations/backups.md).

Running `dockmesh serve` with no variables set uses `/var/lib/dockmesh`. `make dev` sets `DOCKMESH_DATA_DIR` to the checkout, so development data stays in `./data` and `./stacks`. A server started without any env file, `DOCKMESH_DATA_DIR` or `DOCKMESH_DB_PATH` from a directory that holds `data/dockmesh.db` uses that directory as its data root, the way source runs up to 0.5.x kept `./data` and `./stacks`; an admin notice says so until a config names the data root (`sudo dockmesh system migrate-layout --checkout <dir>` writes one). A directory with `data/` but no `dockmesh.db` in it does not count, and neither does one that others could have planted: the directory, `data/` and the database must not be symlinks, must be owned by root or the server's user and must not be writable by group or others, the database must have one hard link, and every directory above must pass the same owner and write check (a sticky `/tmp` does not). `/` (the working directory of a systemd service) never counts. When the directory fails the check and nothing else configures the server, `dockmesh serve` refuses to start there and creates nothing at the default data root. A file or symlink at `data/dockmesh.db` in the server's working directory keeps the setup wizard closed when the server uses another data root. The notice shows the `migrate-layout --checkout` command only for a checkout root owns; otherwise it suggests setting `DOCKMESH_DATA_DIR`.

## Stack directory

Each stack is one directory under the stacks root. The name must be 2 to 63 characters of `a-z`, `0-9` and `-`, starting and ending with a letter or digit; `dockmesh`, `agent`, `system`, `api`, `admin` and `config` are reserved.

| File | Meaning |
|---|---|
| `compose.yaml` | The stack definition (0644) |
| `.env.age` | Stack variables, age-encrypted (when `DOCKMESH_SECRETS_ENCRYPT_ENV` is not `false`) |
| `.env` | Stack variables in plaintext (0600), when encryption is off |
| `compose.<env>.yaml` | Environment overlay, for example `compose.staging.yaml` |
| `.dockmesh.meta.json` | Dockmesh metadata such as the active environment |
| other files | Kept, for example files uploaded by `dmctl stacks adopt`, synced from Git, or written by containers through relative bind mounts |

Deploys do not run from this directory. Dockmesh writes `compose.yaml` and the decrypted `.env` to a temporary directory (`dockmesh-deploy-<stack>-*` under the system temp dir), parses the project there and deletes it afterwards. Relative bind mounts such as `./config:/etc/app` are pointed back at the stack directory, so `./config` means `<stacks root>/<stack>/config`. Containers deployed by older versions may still have bind mounts into a deleted temporary directory; the next deploy copies their data into the stack directory first, and scaling or rolling updates are refused until the stack has been redeployed. See [Stacks](../concepts/stacks.md).

## Backups

A local backup target without a path writes to `backups/` in the data directory (`/var/lib/dockmesh/data/backups` on an installer setup). An install that already had archives in `./data/backups` below the server's working directory keeps writing there; the directory is chosen once and saved as the `backups.empty_path_dir` setting.

Local targets can only write below allowed directories, the `backups.local_roots` setting. By default these are `/srv/backups` and `<data directory>/backups`; on upgrade, directories that existing jobs already used are added, and admins get a notice to review them. A path outside every allowed directory is refused. The `dockmesh` service user must be able to write the target directory, and the unit only lets the service write to the allowed directories it knew when it was written: after adding one, use **Allow writing** on the Backups page (it restarts the service with a rewritten unit), or run `sudo dockmesh system write-unit` and restart the service.

Archives are written as `jobs/<job id>-<job name>/<timestamp>-r<run id>.tar.gz`, with `.age` appended when encrypted. Archives of older versions stay where they are and are still managed there. A system backup archive contains `dockmesh.db`, `stacks/...` and `data/...`; it leaves out `data/backups/`, database snapshots and the staged and replaced files of a system restore. See [Backups](../operations/backups.md).

## Installed files

| Path | Installed by | Purpose |
|---|---|---|
| `/usr/local/bin/dockmesh` | `install.sh` (`DOCKMESH_INSTALL_DIR`) | Server binary |
| `/usr/local/bin/dockmesh.bak` | `install.sh` on upgrade | Previous binary, for rollback |
| `/usr/local/bin/dmctl` | `install.sh` | CLI client |
| `/usr/local/bin/grype` | `install.sh` unless `DOCKMESH_NO_SCANNER=1` | Vulnerability scanner |
| `/usr/local/share/dockmesh/install-agent.sh` | `install.sh` (`DOCKMESH_ASSET_DIR`) | Served at `/install/agent.sh` on the agent port |
| `/usr/local/share/dockmesh/bin/dockmesh-agent-linux-amd64`, `dockmesh-agent-linux-arm64` | `install.sh` | Agent binaries, served at `/install/{name}` and to agent upgrades (`DOCKMESH_BINARY_DIR`) |
| `/etc/systemd/system/dockmesh.service` | `dockmesh system write-unit`, run by `install.sh` and `dockmesh setup apply` | Service unit, user `dockmesh`, group `dockmesh` plus `docker`; rewritten on every upgrade |
| `/etc/systemd/system/dockmesh.service.d/*.conf` | you | Local changes to the unit; Dockmesh never writes or removes them |
| `/etc/dockmesh/dockmesh.service.prev` | `dockmesh system write-unit` | The unit the last write replaced (`write-unit --restore`) |
| `/etc/systemd/system/dockmesh-update.path`, `dockmesh-update.service` | `dockmesh system write-unit` | Root updater: the path unit starts the oneshot `dockmesh update apply` when the server writes an update request; rewritten on every upgrade |
| `/var/lib/dockmesh-update/` | `dockmesh update apply` | Root-only working directory of the updater: the verified copy of the release archive, its journal and the files it replaced, until the update is confirmed |
| `/usr/local/bin/dockmesh.prev` | `dockmesh update apply` | The binary the last update replaced |
| `<data root>/update/` | the server | Release files the server downloaded and the request for the root updater; the updater writes `pending` while an update runs and `result.json` when it ends |
| `<data root>/agent-release/<version>/` | the server | Signed release of the server's own version (`checksums.txt`, its signature, the archive per agent architecture), fetched once and served to managed agents |
| `<database>.pre-update.bak` | `dockmesh update apply`, and `install.sh` on upgrade | Database as it was before the last update, put back on a rollback |
| `/Library/LaunchDaemons/dev.dockmesh.service.plist` | macOS | launchd job; logs in `/usr/local/var/log/dockmesh.log` and `.err` |

Linux release archives contain the agent for both architectures, and `install.sh` installs both, whatever the server's own architecture. On macOS, the archive has one agent binary, which `install.sh` installs as `dockmesh-agent-darwin-<arch>`; the agent installer only enrolls Linux hosts and needs the Linux binaries, so copy them from a Linux archive into the asset `bin/` directory if a macOS server should enroll agents (macOS servers are [not supported](../getting-started/supported-systems.md#not-supported)).

The server writes its log to stdout and stderr, so on Linux read it with `journalctl -u dockmesh`.

## Agent hosts

`install-agent.sh` (Linux with systemd only) picks the `amd64` or `arm64` agent from `uname -m` and creates:

| Path | Purpose |
|---|---|
| `/var/lib/dockmesh-agent/` | Agent data directory (`DOCKMESH_DATA_DIR`, 0700, owned by `dockmesh-agent`, or by root for an agent installed with `--as-root` before 0.6.0 and not switched) |
| `/var/lib/dockmesh-agent/agent.crt`, `agent.key` | Client certificate (365 days, renewed over the connection when less than 30 days are left) and key |
| `/var/lib/dockmesh-agent/ca.crt` | Server CA received at enrollment |
| `/var/lib/dockmesh-agent/enroll-ca.pem` | Server CA written by the installer, used to check the server during enrollment |
| `/var/lib/dockmesh-agent/agent.url` | Saved `wss://` server URL |
| `/var/lib/dockmesh-agent/bin/dockmesh-agent` | Legacy agents (installed by 0.5.x or earlier) only: the agent binary, replaced in place by upgrades |
| `/var/lib/dockmesh-agent/stacks/<stack>/` | Mirror of stacks deployed to this host: `compose.yaml`, `.dockmesh.meta.json` and the other files of the stack directory on the server, plus relative bind-mount data. `DOCKMESH_STACKS_DIR` in `agent.env` puts new stacks elsewhere |
| `/var/lib/dockmesh-agent/staging/` | Temporary deploy directories |
| `/var/lib/dockmesh-agent/stackfiles/` | One record per stack of the files the agent wrote into its stack directory, so a later deploy replaces or removes only those |
| `/var/lib/dockmesh-agent/stacklinks/` | One record per stack of the links out of its directory that its last deploy mounted, so a later deploy notices a new or changed one. `{}` for a stack without such links |
| `/usr/local/bin/dockmesh-agent` | Agent binary, owned by root and replaced only by the root updater (old one kept as `dockmesh-agent.prev`); on legacy agents a copy refreshed at every service start |
| `/var/lib/dockmesh-agent/update/` | Managed agents: release staged for the root updater, its `request`, `pending` and `result.json`, and `running` (the version that connected last) |
| `/var/lib/dockmesh-agent-update/` | Managed agents: the root updater's own working directory (root only) |
| `/etc/dockmesh-agent/agent.env` | Environment file (0640) |
| `/var/lib/dockmesh-agent/enroll-token` | Enrollment token; the agent deletes it after enrolling |
| `/etc/dockmesh-agent/refresh-path-copy` | Legacy agents only: script that refreshes the copy in `/usr/local/bin` |
| `/etc/systemd/system/dockmesh-agent.service`, `dockmesh-agent-update.path`, `dockmesh-agent-update.service` | Service unit and the units of the root updater |

With SELinux on, the installer resets the label of `/usr/local/bin/dockmesh-agent` with `restorecon`, and the root updaters do the same for every file they swap in.

Agents installed by older releases used `/var/lib/dockmesh` as their data directory, the same as the server default. A re-run of the installer keeps the data directory named in `agent.env`, but moves the agent's files out of a directory that belongs to a Dockmesh server. Without `DOCKMESH_DATA_DIR` the agent uses `/var/lib/dockmesh-agent`, or `/var/lib/dockmesh` when only that directory holds an enrollment.

Re-running the installer with a new token keeps the old certificate until the new one is written.

## Reverse proxy volumes

When the reverse proxy is enabled, the `dockmesh-proxy` container stores Caddy's state in two named Docker volumes: `dockmesh-caddy-data` (certificates, ACME account) and `dockmesh-caddy-config`. They live with your other Docker volumes, not in the Dockmesh data root.
