---
title: Set up the server
description: Finish a new install in the browser with the setup code, choose the data directory and the certificate, or set the server up from a file.
---

A new install has no configuration and no account. The installer starts the server in setup mode and prints a link with a setup code; the wizard behind that link asks for the rest and writes the configuration. For Ansible, cloud-init and other installs without a browser, use a [setup file](#setup-file) instead.

This page describes Linux with systemd. Finish the setup right after installing, from a network you trust. To install Dockmesh first, see [Installation](../getting-started/installation.md).

## Setup code

The installer ends with a box like this:

```text
┌ Finish the setup in your browser ─────────────────────────────┐
│                                                               │
│   https://192.168.1.20:8080/setup#K7QD-3MXA-9PRT              │
│                                                               │
│   Setup code   K7QD-3MXA-9PRT                                 │
│   Valid until  14:32 (2 hours)                                │
│                                                               │
│   Your browser will warn about the certificate. Check that    │
│   it shows this SHA-256 fingerprint before you continue:      │
│   3F:A2:…                                                     │
│   …:9C                                                        │
│                                                               │
│   New code:    sudo dockmesh setup new-code                   │
└───────────────────────────────────────────────────────────────┘
```

1. Open the link. Your browser warns about the certificate, because it is signed by this server's own CA. Continue only if the browser shows the fingerprint from the box.
2. The page puts the code from the link into the field and removes it from the address bar. Select **Continue**. Without the link, open `/setup` and type the code; lower case, spaces and missing dashes are fine.

The code proves that you have access to the server. Before it is entered, the server answers only the code form, a bare status and the health checks. The part of the link after `#` is never sent to the server, so the code doesn't end up in a log.

| Limit | What happens | What to do |
|---|---|---|
| 2 hours after the code was created | The code expires, and so does an open setup session | Get a new code |
| 5 wrong codes from one address in 15 minutes | That address has to wait | Wait up to 15 minutes, or continue from another address |
| 20 wrong codes in total | The setup is locked for everyone | Get a new code |

Restarting the server doesn't reset these limits. The lock also means that someone on your network who guesses codes can block the setup until you create a new one.

Get a new code on the server at any time:

```bash
sudo dockmesh setup new-code
```

It prints the code, the link and the fingerprint. The previous code stops working. The code is stored only as a hash and can't be shown again.

One browser runs the setup at a time. Entering the code in another browser takes the setup over, and the first window says so. If that wasn't you, create a new code.

## New installation or restore

After the code, choose how to start:

- **New installation** creates an empty Dockmesh with a new admin account. The sections below follow its steps. Nothing is written until you select **Install** on the **Review** step, and you can go back to any finished step.
- **Restore from backup** brings back a system backup from another server. It asks for the [data directory](#data-directory), then for the backup file and, if the backup is encrypted, the backup key file exported from the old server. Accounts, settings and stacks come from the backup. Ports and the TLS option don't: the server starts with the Dockmesh certificate on port 8080, and you change that in `dockmesh.env` afterwards. See [Rebuild a server](../operations/disaster-recovery.md#rebuild-a-server).

## Admin account

The first account gets the Admin role on everything. The username has 3 to 32 lower-case letters, digits, dots, dashes or underscores, the password at least 12 characters, and the two must differ. The email address is optional. **Generate** fills in a 20-character password and shows it once, so store it before you go on.

Add more people after the setup, see [Users](../admin/users.md).

## Data directory

The data directory holds the database, the keys and, by default, the stacks. The default is `/var/lib/dockmesh`. The wizard lists the disks of the server; **Use** fills in a directory on that disk. Network shares and filesystems without Unix permissions can't be used, and Docker's own directories are not listed.

The directory must

- be an absolute path of letters, digits and `. _ - /`, not a system directory and not inside `/var/lib/docker`, and not a symbolic link,
- have a parent directory that exists; the parent and every directory above it must belong to root and be writable only by root,
- not exist yet, or be empty and belong to the `dockmesh` account. Let setup create it: a directory you make with `mkdir` belongs to root and is refused,
- be on a local filesystem such as ext4, xfs or btrfs with at least 200 MiB free. Below 2 GiB you get a warning.

The data directory can't be changed in the UI later, so choose a disk with room for backups.

### Stacks on another disk

Stacks go to `<data directory>/stacks`. **Change the stacks directory** puts them elsewhere; Dockmesh then adds that directory to the paths its service may write to.

Outside the data directory, setup creates only a directory named `stacks` or starting with `dockmesh-stacks`, directly in `/srv`, `/opt`, `/data`, `/mnt` or `/media` or in a disk mounted below one of them. `/srv/stacks` and `/mnt/disk1/stacks` work. For any other place, create an empty directory for the `dockmesh` account first; every directory above it must belong to root:

```bash
sudo install -d -o dockmesh -g dockmesh -m 0750 /srv/apps/stacks
```

## Address and ports

| Field | Default | Meaning |
|---|---|---|
| **Base URL** | The address in your browser | Where people open Dockmesh. Invite links and single sign-on use it. If you change the web port, change it here too |
| **Web port** | 8080 | Port of the web UI and the API, 1024 or higher: the service may not open lower ports, and the step refuses them. For 443 let Caddy or your own proxy handle TLS |
| **Agent port** | 8443 | Port remote hosts connect to, 1024 or higher; it must differ from the web port |
| **Agent URL** | `wss://<host of the base URL>:<agent port>/connect` | Where agents connect. **Change** sets another address, for example when agents reach the server by a different name |

**Test connection** checks that the server can reach the base URL. It only connects to public addresses and to this server's own addresses on port 80, port 443 and the port the wizard runs on. The Dockmesh certificate counts as trusted. If it doesn't cover the name in the base URL, the test says so, because browsers keep warning about that name. A web port you have just changed can't be tested before the install. A failed test doesn't stop you; a port that another program uses or the service may not open does.

## TLS

Choose who provides the certificate for the web UI. The option sets `DOCKMESH_TLS_MODE` in `/etc/dockmesh/dockmesh.env`.

| Option | Mode | Use it when |
|---|---|---|
| **Dockmesh certificate** (default) | `internal` | You run Dockmesh on a LAN or VPN and have no certificate |
| **My own certificate** | `file` | You already have a certificate for the name, for example a wildcard certificate |
| **Let Caddy get a certificate** | `caddy` | The server has a public DNS name and ports 80 and 443 are free |
| **Behind my own reverse proxy** | `proxy` | You already run nginx, Traefik or another proxy that handles TLS |

### Dockmesh certificate

The server signs the certificate with its own CA, the one that also signs the agents' certificates. Browsers warn until they trust that CA. The certificate is the one setup mode serves, so its fingerprint stays the same after the setup.

Compare the fingerprint on every device that shows the warning, and take the value from the server, not from the page you are checking: from the installer's box, from `sudo dockmesh setup new-code` during the setup, or from the log, which shows it at every start:

```bash
sudo journalctl -u dockmesh | grep 'internal certificate'
```

To get rid of the warning, import the CA certificate into the trust store of your devices. Save it on the server and copy it from there over SSH:

```bash
sudo cat /var/lib/dockmesh/data/agents-ca.crt > dockmesh-ca.pem
```

With another data directory, the file is `<data directory>/data/agents-ca.crt`.

This works only for the addresses in the certificate: the server's host name and its IP addresses. A different DNS name in the base URL is not covered, and browsers keep warning about it. Use your own certificate or Caddy for such a name.

A device that trusts this CA accepts every certificate signed with its key `agents-ca.key`. The key is on the Dockmesh server and in its system backups, so encrypt those. Import the CA only on devices you manage, and remove it there after `dockmesh ca rotate`.

The certificate is valid for five years. When Dockmesh starts in its last 30 days, it issues a new one with a new fingerprint. Apple asks for certificates valid for at most 825 days, so Apple devices can keep warning even with the CA imported.

### My own certificate

Enter the absolute paths of the certificate with its chain and of the key, both PEM. The `dockmesh` account must be able to read them; the wizard names the file it can't read. Every directory above them must belong to root, be writable only by root and not be a symbolic link, for example `/etc/ssl/dockmesh`; the step names the directory that isn't. A key that doesn't belong to the certificate or an expired certificate stops the step. A certificate that doesn't cover the base URL's host, or ends within 30 days, gets a warning.

Dockmesh reloads the files when they change, so a renewal needs no restart. If a new pair doesn't load, the old one stays in use.

### Let Caddy get a certificate

Caddy runs as the container `dockmesh-proxy` and gets a Let's Encrypt certificate at the first start. The base URL must be `https://` with a public DNS name and no port, for example `https://dockmesh.example.com`, and the **Reverse proxy** step becomes required, with an email address for Let's Encrypt. Dockmesh then listens on `127.0.0.1:8080` only, and setup creates the proxy route for the name.

A name that doesn't resolve stops the step. A name that points to another address gets a warning: that works behind NAT if ports 80 and 443 are forwarded to this server.

### Behind my own reverse proxy

Dockmesh serves plain HTTP on the **Listen address** (default `127.0.0.1`), and your proxy handles TLS. Enter the URL your proxy serves as the base URL.

Dockmesh believes the client address a proxy sends only from **Trusted proxies**. By default that is the listen address alone, or only this machine itself when Dockmesh listens on all addresses. If the proxy runs on another machine, enter its address there, and only that: whoever connects from a trusted address can choose the client address that rate limits and the audit log use. Networks wider than /8 (IPv6 /32) are refused. On a listen address other machines can reach, the traffic between proxy and Dockmesh is not encrypted; allow the web port in the firewall only from the proxy.

Agents don't use this HTTP proxy. They connect to the agent port directly, or through TCP passthrough; see [Agent port](../features/multi-host.md#agent-port). Proxy headers and firewall rules are in [Security hardening](../operations/hardening.md#network-exposure).

## Reverse proxy and notifications

Both steps are optional, and **Skip for now** leaves them for later.

- **Reverse proxy** turns on the managed Caddy for your stacks. Ports 80 and 443 must be free, and Docker must be able to pull the Caddy image. Caddy starts together with the server after the setup. See [Reverse proxy](../features/reverse-proxy.md).
- **Notifications** adds one channel, for example email or ntfy. **Send test** sends a message right away. The values stay in your browser until you install. See [Notifications](../features/notifications.md).
  The same step sets how many days a new image waits before Dockmesh announces it as an update, 3 by default (0 announces at once). **Skip for now** skips only the channel and keeps this value. Change it later under **Settings → Updates**. See [Minimum age](../features/image-updates.md#minimum-age).

## What setup writes

**Review** shows all answers. **Install** then

1. creates the data directory and checks the new configuration,
2. creates the database and your account, or restores the backup,
3. writes `/etc/dockmesh/dockmesh.env` (owner root, group `dockmesh`, mode 640) and the service unit `/etc/systemd/system/dockmesh.service`,
4. restarts Dockmesh once and opens the sign-in page at the base URL, or shows the link if your browser can't reach the new address yet.

The base URL, the agent URL, the proxy choice, the notification channel and the minimum age of image updates go into the database. Change the two URLs under **Settings → General**, without a restart, unless `DOCKMESH_BASE_URL` or `DOCKMESH_AGENT_PUBLIC_URL` in `dockmesh.env` overrides them. Ports and the TLS option are in `dockmesh.env`; edit the file and run `sudo systemctl restart dockmesh`. The directories are there too, but moving one also means moving its files and running `sudo dockmesh system write-unit` before the restart. All variables are in [Environment variables](../reference/environment-variables.md), all paths in [Filesystem layout](../reference/filesystem-layout.md).

Don't edit the service unit. Every upgrade writes it again from the template of the new version. Put your changes into a drop-in, which Dockmesh never touches:

```bash
sudo systemctl edit dockmesh     # writes /etc/systemd/system/dockmesh.service.d/override.conf
sudo systemctl restart dockmesh
```

### If Dockmesh does not start

If the server doesn't come up with the new configuration, it goes back to setup mode and nothing is deleted: what setup created keeps its name with `.failed-<time>` appended. Select **Back to data directory** or **Try again** and enter the setup code once more; if it has expired, get a new one. The reason is in the log of the updater:

```bash
sudo journalctl -u dockmesh-update -n 50
```

If the server doesn't answer within 3 minutes, check the service itself:

```bash
sudo systemctl status dockmesh
sudo journalctl -u dockmesh -n 50
```

## Setup file

A setup file holds the wizard's answers as YAML. There is no setup mode and no setup code then. A small file for a new server:

```yaml
data_dir: /var/lib/dockmesh
admin:
  username: admin
  password_file: /root/dockmesh-admin-password
address:
  base_url: https://192.168.1.20:8080
tls:
  mode: internal
```

`dockmesh setup example` prints a template with every key; run it on any machine with Dockmesh 0.6 or later. The keys are described in the [CLI reference](../reference/dockmesh-cli.md#setup-apply).

Create both files readable by root only, fill them in, and run the installer:

```bash
sudo install -m 600 /dev/null /root/dockmesh-setup.yaml
sudo install -m 600 /dev/null /root/dockmesh-admin-password
sudoedit /root/dockmesh-setup.yaml /root/dockmesh-admin-password
curl -fsSL https://get.dockmesh.dev | sudo DOCKMESH_SETUP_FILE=/root/dockmesh-setup.yaml bash
```

The installer checks the file, applies it as its last step and prints the address, the certificate fingerprint and the admin to sign in as. Delete the password file afterwards (`sudo rm /root/dockmesh-admin-password`), and other secret files you no longer need. If the installer already ran with `DOCKMESH_NO_BOOTSTRAP=1`, apply the file by hand. `--dry-run` only checks it:

```bash
sudo dockmesh setup apply --file /root/dockmesh-setup.yaml --dry-run
sudo dockmesh setup apply --file /root/dockmesh-setup.yaml
```

- Passwords, tokens and keys are never written into the file. It names files that hold them (`password_file`), and a plain `password:` is refused.
- The setup file and every file it names must belong to root, and they and their directories must be writable only by root. If others can read one of them, you get a warning and the setup continues.
- On a server that is already set up, the file is not applied: the installer warns and runs an upgrade, and `setup apply` refuses.

`dockmesh init` is deprecated and goes away in 0.7.0. Until then it is a wrapper on `setup apply`; switch scripts that use it to a setup file. See [init](../reference/dockmesh-cli.md#init).

## Unfinished installs from before 0.6

An install from before 0.6 whose setup was never finished stays closed after the upgrade until you run `sudo dockmesh setup new-code`. It keeps its data directory, port and TLS settings, so the wizard skips those choices, creates your account and saves the base URL without a restart. Its setup mode may still use plain HTTP; finish it from a network you trust.
