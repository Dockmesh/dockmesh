---
title: Reverse proxy
description: The optional Caddy container Dockmesh manages on the server host, how to turn it on, sites, site options, path routes, upstream TLS, Caddyfile import, Caddy versions, automatic image updates and certificates.
---

Dockmesh can run a Caddy reverse proxy for you. It isn't built into the binary: when the proxy is enabled, Dockmesh runs Caddy as a Docker container on the server host and configures it through Caddy's admin API. Caddy serves your sites over HTTPS with certificates it obtains itself (see [TLS modes](#tls-modes)). The proxy is off by default. If you already run Traefik, nginx or another proxy, keep it off.

Everything below happens on **Reverse proxy** in the sidebar, which has the tabs **Sites**, **Certificates**, **Activity** and **Caddy**.

## The proxy container

| Property | Value |
|---|---|
| Container name | `dockmesh-proxy` |
| Image | the official `caddy` image, Caddy 2.11.x pulled by digest: `caddy:2.11.7` until the first [image update](#automatic-image-updates), then the digest the signed channel manifest names (see [Caddy version](#caddy-version)) |
| Network | host network, listens on `:80` and `:443` |
| Admin API | Unix socket `<data dir>/caddy-admin/admin.sock`, reachable only by the Dockmesh user. The managed proxy needs Dockmesh installed directly on the host, not in a container |
| Restart policy | `unless-stopped` |
| Volumes | `dockmesh-caddy-data` (certificates), `dockmesh-caddy-config` (config) |
| Labels | `dockmesh.managed=true`, `dockmesh.component=proxy` |

Ports 80 and 443 must be free on the server host. The admin API has no authentication of its own: only processes that can enter the socket directory (Dockmesh and root) can reach it, and it refuses requests from browsers. Anyone who can start containers on the server host (members of `docker`, users who may deploy stacks there) can bind-mount the directory and reach it too; see [Security hardening](../operations/hardening.md). If moving an older proxy container to the socket fails, that container keeps its admin API on `127.0.0.1:2019` and admins get a notice; while it shows, any process on the host can reconfigure Caddy.

Caddy starts from the last config Dockmesh pushed (`caddy run --resume`), so a container that restarts on its own keeps serving its sites. Dockmesh also compares Caddy's running config with the saved sites every 30 seconds and pushes them again if they differ. On a server start the container is kept when it still matches the expected image and settings; otherwise it is replaced.

In the containers list `dockmesh-proxy` is marked as a system container and shown read-only. Only admins can stop, remove or update it, and only admins can browse or back up its two volumes, since they hold the TLS private keys and the proxy's credentials. See [Containers](./containers.md#dockmeshs-own-containers).

## Turn it on and off

Click **Enable proxy** on the **Reverse proxy** page. Dockmesh pulls the Caddy image if needed, starts the container and applies every saved site. The choice is stored in the `proxy_enabled` setting, so the proxy starts again on every server boot. If the container exists but isn't running, the page offers **Start** instead.

To turn it off, open the actions menu next to **New site** and choose **Stop the proxy…**. This stops and removes the container and stores `proxy_enabled=false`. Sites stay saved, and both volumes are kept, so issued certificates survive.

Enabling needs `proxy.create`, stopping needs `proxy.delete` (`POST /api/v1/proxy/enable`, `POST /api/v1/proxy/disable`). `DOCKMESH_PROXY_ENABLED=true` in the server environment turns the proxy on only as long as `proxy_enabled` has never been stored. Once you enable or stop the proxy on the page, the stored choice wins over the variable.

## Sites

Click **New site** and enter the hostname. The dialog then asks where the site should go:

| Choice | What you pick |
|---|---|
| **A container** | A container on the server and one of its published ports; the upstream becomes `localhost:<port>` |
| **A container on another host** | A host with an agent, one of its containers and a port; traffic goes through the agent's tunnel, no published port needed (see [Containers on agent hosts](#containers-on-agent-hosts)) |
| **A Swarm service** | A cluster, one of its services and a port; each connection goes through the agent of a node that runs one of the service's tasks (see [Swarm services](#swarm-services)) |
| **Another address** | Any `host:port`, such as a NAS, a router or a service on another machine (`192.168.10.40:5001`) |

Caddy runs on the server's host network, so it reaches containers on the server through their published ports. Docker container names don't resolve there. Containers on agent hosts can be reached through the agent tunnel, or like any other machine by the host's address and a published port.

Then choose the certificate (see [TLS modes](#tls-modes)) and, optionally, open the **Advanced** step to set [site options](#site-options). **Create site** saves the site.

Rules Dockmesh checks:

- One hostname per site. It can't be `localhost`, a loopback address or a bare `*`.
- The upstream must be a plain `host:port`: no scheme, path, placeholder or socket, and it can't point at the proxy's admin API. A container on an agent host is stored as `container:<host id>/<container name>:<port>`, a Swarm service as `swarm:<cluster id>/<service name>:<port>`.

A site that breaks these rules (for example one saved by an older version) isn't served, and admins get a notice listing it.

Creating a site runs as an operation with live progress: **Save the site**, **Apply the Caddy configuration** and **Get a certificate**. The certificate step waits up to 3 minutes for Caddy to obtain or serve the certificate; after that, or when you cancel it, the site stays and Caddy keeps trying. The step is skipped for HTTP-only sites. The progress also appears in the operations indicator in the top bar, and **Show last creation steps** in a site's menu opens it again. See [Monitoring](./monitoring.md#running-operations).

Every change sends the whole config to Caddy's `/load` endpoint, without restarting the container. A site can be switched off and keeps its settings. Click a site to open its page, with the tabs **Overview**, **Options** and **Config**.

| Action | Permission |
|---|---|
| View sites, certificates, activity, version and settings | `proxy.view` |
| Enable the proxy, create sites, import a Caddyfile | `proxy.create` |
| Edit sites and options, switch them on or off, change the Caddy version and proxy settings, change the image update mode, **Check now**, **Update now** | `proxy.update` |
| Delete sites, stop the proxy | `proxy.delete` |

The proxy is server-wide: these permissions only count from an assignment on everything. See [Permissions](../concepts/permissions.md). A site whose upstream is a container on an agent host also needs `containers.view` on that container to be created, edited, switched on or off, or deleted. A site whose upstream is a Swarm service needs `stacks.view` on the service's stack on that cluster, or `containers.view` on the cluster for a service that belongs to no stack. When the service no longer exists, its stack is unknown, so only `containers.view` on the cluster allows changing or deleting the site.

### Containers on agent hosts

Caddy stays on the server. For a site that points at a container on an agent host, Dockmesh opens a unix socket next to the proxy's admin socket for Caddy to connect to (only Dockmesh and root can reach it), and carries each connection over the agent's existing outbound connection to the server. The agent host needs no open port and the container needs no published port, so this also works when the agent sits behind NAT. Certificates, DNS challenges and site options work as for any other site.

The agent decides on its own which containers it connects to. It only connects to a container that:

- carries the label `dockmesh.tunnel=true` set on the container itself (in the compose file under `labels:`, or `--label`); the same label inherited from the image doesn't count,
- is running and doesn't use the host network,
- exposes the port as TCP (`EXPOSE`, `expose:` or a published port), or lists it in the label `dockmesh.tunnel.ports` (see below),
- has an address on a Docker bridge network (the default network of a stack is one). Overlay, macvlan and ipvlan addresses are never used, and the connection is bound to the bridge, so it can't reach the host's LAN or the host itself.

For an image that doesn't expose the port your site needs, set the label `dockmesh.tunnel.ports` on the container with a comma-separated list, for example `8080,9000`. As with `dockmesh.tunnel`, a value inherited from the image doesn't count. A list with a malformed entry counts as empty.

A site follows the container's name: once a stack is gone, another stack on that host that uses the name and the label gets the site's traffic. Delete the site or switch it off together with its stack.

The two `dockmesh.tunnel` labels are the only `dockmesh.` labels a compose file may set, and only under a service's `labels:`. To deploy a stack that uses them, the agent of the host or of the Swarm manager must be 0.7.0 or newer; an older one refuses the deploy with "reserved for Dockmesh" or ignores the labels.

The agent looks up the container's address for every new connection, so a recreated container with a new address keeps working. The dialog lists only containers with the label on the chosen host; until a container has it, every request answers 502 and the site page shows the agent's reason under **Last error**.

```yaml
services:
  web:
    image: ghcr.io/example/app:1.4
    expose: ["8080"]
    labels:
      dockmesh.tunnel: "true"
```

The site page shows the tunnel traffic since the server started: open connections, connections since start, failed ones, bytes in and out, and the last error.

How it works and what to expect:

- Each agent keeps four tunnel connections to the server's agent port (the same port as its control connection, `8443` by default) and spreads requests over them, so a large download doesn't hold up small requests. WebSockets, HTTP/2 and long downloads work. They need an agent of this version or newer; older agents keep working, but sites to their containers answer 502.
- When the agent's connection drops, new requests work again as soon as it reconnects (usually within a second after a clean drop). Connections that were open at that moment, such as a WebSocket or a long download, end and the client has to reconnect, as with a restarted backend.
- All traffic goes through the server. When the server is in the cloud and the agent at home, every request crosses the home uplink, so throughput is bounded by the slower of the server's and the agent's connection.
- On a link with about 100 ms round trip whose upload is saturated by a large download, small requests in parallel can take several hundred milliseconds. This is the uplink's queue and happens on a direct connection too.
- The tunnel uses BBR congestion control when the kernel of the host already has it loaded, which keeps throughput up on links with packet loss. Dockmesh never loads kernel modules or changes sysctls; when a host with container sites runs without BBR, admins get a notice with the command to load it.
- Connections that carried no data in either direction for an hour are closed, as are a site's open connections when it is switched off, deleted or pointed elsewhere. One site carries at most 1024 connections at a time.

### Swarm services

A site can point at a service of a [Swarm cluster](./swarm.md). Caddy sees one upstream; for every new connection the server picks a node that runs a task of the service and opens the connection through that node's agent tunnel, as for [containers on agent hosts](#containers-on-agent-hosts). The service needs no published port, and nodes behind NAT work.

- **Node choice.** The node with the fewest open connections, among the nodes that run a task and have an agent that supports Swarm routes. When the node refuses or can't be reached, the next one is tried before the request fails. On a node with several tasks, the agent takes them in turn.
- **Task list.** Dockmesh reads the service's tasks from a manager every 5 seconds while the site is on, and again right after a failed connection, so a task that moves to another node is followed. When no manager answers (a manager failover), the last list is used for up to 60 seconds; then requests answer 502 and the site page shows "cluster unreachable".
- **No sticky sessions.** Connections are spread across nodes per connection, as with the Swarm VIP. Extra upstreams and load-balancing policies (`round_robin`, `client_ip_hash`, …) are refused for a Swarm site.
- **The server's own node.** When the server's host is a node of the cluster, the server connects to its tasks itself, with the same checks as an agent. It can't bind the connection to the bridge as an agent does (that needs root), so it checks that the address lies inside the `docker_gwbridge` subnet and is none of the host's own addresses.

Each task container must allow it, as for container sites:

- the label `dockmesh.tunnel=true` on the container, which in a Swarm stack is the service's `labels:` (not `deploy.labels`, which label the service, not its containers),
- the port exposed by the image, or listed in `dockmesh.tunnel.ports`,
- at least one network that is not `internal`. The agent connects to the task's address on `docker_gwbridge`, which Docker gives every task on a non-internal overlay. **Services only on internal overlay networks can't be proxied yet.**

```yaml
services:
  web:
    image: ghcr.io/example/app:1.4
    labels:
      dockmesh.tunnel: "true"
      dockmesh.tunnel.ports: "8080"
    deploy:
      replicas: 3
```

The site page lists the nodes connections go to, with their tasks and open connections, and the nodes it can't reach with the reason: no Dockmesh agent on the node, the agent is offline or too old, or the node's identity is not verified. A refusal by a node's agent (for example a missing label) shows on that node's line.

Only the tasks the manager lists as running for the service are ever connected to: a standalone container that copies the service's labels is never a target.

## Site options

The **Options** tab of a site edits its options in six groups. Every option starts at Caddy's default. Options with side effects carry a warning that says what happens. **Save options** sends the whole set; Dockmesh checks every value and shows a rejected one next to its field. The **Config** tab shows the Caddy JSON the saved site produces. Users without `proxy.update` see the options read-only, with header values hidden.

| Group | Options |
|---|---|
| **Routing** | **More upstreams** (requests are shared with the site's destination), **Load balancing** (**Random (Caddy default)**, **Round robin**, **Fewest connections**, **First available**, **Same client, same upstream**), **Health check path**, **Redirect www.&lt;host&gt;**, [upstream TLS](#upstream-tls), **Requests that match no path** (proxy to the backend, redirect, or respond 404; see [Path routes](#path-routes)) |
| **HTTPS** | **Also serve plain HTTP** instead of redirecting, HSTS (one year) |
| **Performance** | **Stream responses** (for server-sent events and live logs), **Buffer uploads** (up to 4 MiB per request; off streams uploads through), **Connect timeout**, **Read timeout**, **Write timeout** (durations like `30s` or `1h`, up to `168h`), **Largest upload**, **Keep streams on reload** (WebSockets stay open this long after a config change), **Compress responses** (zstd or gzip) |
| **Access** | **Password protection** (basic auth users), **IP addresses** (**Everyone**, **Only the addresses below**, **Everyone except the addresses below**), **Ask an auth service first** (forward auth, for example Authelia or Authentik, with headers copied from its answer) |
| **Headers** | **Security headers** (nosniff, SAMEORIGIN frames, strict referrer policy), **Send X-Forwarded-Port**, headers set on or removed from requests to the upstream and responses to visitors |
| **Logs** | **Access log**: one line per request in `docker logs dockmesh-proxy` |

Values can't contain Caddy placeholders (`{…}`), and you can't add raw Caddy directives.

Some values are write-only: once saved they are never shown again, not even to admins or in the config preview, and leaving the field empty keeps the stored value.

- Basic-auth passwords (8 characters or more) are stored as bcrypt hashes.
- Request headers marked **Secret**, such as an `Authorization` or API-key header for the app. When the site gets an upstream it didn't have before, enter the value again. Response headers can't be secret, since every visitor receives them.
- The query of the forward-auth URL, which can hold a token. A URL saved without a query keeps the stored one as long as scheme and host stay the same; **Remove the stored query** drops it.

Users who can view but not edit the proxy see every header value as `********` and the forward-auth URL only as `scheme://host:port`.

Write-only keeps values out of the UI and the API. It doesn't protect them from someone who can edit the proxy and points another site, such as the auth service's own site, at a server they control.

Changing a site writes a `proxy.route_update` audit entry that lists what changed (`upstream`, `tls_mode`, `enabled`, `options.<group>`, `paths`), never the values.

### Upstream TLS

By default Caddy talks plain HTTP to the site's backend. **Use HTTPS to the backend** (Options › Routing) turns on TLS for backends that only speak HTTPS, such as a port 443 address:

| Setting | What it does |
|---|---|
| **Server name (SNI)** | The name sent in the TLS handshake and checked against the backend's certificate. A host name, no scheme or port |
| **Host header** | **Keep the visitor's host** (default) or **Use the backend's host**, for backends that serve several sites by name |
| **Certificate check** | **Trust public CAs** (default), **Trust this CA certificate** (paste one or more PEM certificates, up to 64 KB; a private key is refused and only the certificates are stored), or **Don't check the certificate** |

**Don't check the certificate** lets anyone between the proxy and the backend read and change the traffic; use your own CA certificate instead if you can. A site where the site or one of its paths uses it shows **TLS not verified** in the site list, and creating the site or any change to it that leaves the setting on writes a `proxy.route_tls_unverified` audit entry.

### X-Forwarded-Port

Caddy sends `X-Forwarded-For`, `X-Forwarded-Proto` and `X-Forwarded-Host` to the backend on its own, but not the port. **Send X-Forwarded-Port** (Options › Headers, off by default) adds it with the port of the listener that took the request: `443` for HTTPS and `80` for plain HTTP. It applies to the site's backend and to every proxy path. When it's off, an `X-Forwarded-Port` sent by the visitor reaches the backend unchanged; remove it under request headers if the backend trusts it. Behind a port mapping or a CDN the port can differ from the one the visitor used; set a request header named `X-Forwarded-Port` on the site or on a path to send your own value.

## Path routes

The **Paths** tab of a site sends parts of it to other backends, redirects them or blocks them. A typical case is an app behind one domain whose parts need different backends, caching or timeouts, for example Oracle APEX with `/ords` and `/i`.

Each path route has:

| Field | Values |
|---|---|
| **Match** | **Prefix** `/ords` matches `/ords` and everything below it (`/ords/x`), never `/ordsfoo`. **Exact** `/health` matches only that path. Paths are compared without case; a trailing `/` is dropped |
| **Action** | **Proxy**, **Redirect** (an absolute path or an http(s) URL, code 301, 302, 307 or 308) or **Respond** (404 or 403) |
| **Backend** (Proxy) | **Same as the site**, with the site's upstreams, load balancing and upstream TLS, or **Other backend**: its own `host:port` addresses, load balancing, health check and [upstream TLS](#upstream-tls) |
| **Strip prefix** (Proxy, prefix only) | Removes exactly the prefix before passing the request on: `/ords/x` reaches the backend as `/x`, `/ords` as `/` |
| **Request and response headers** (Proxy) | Applied after the site's headers. On the same name the path's value wins, also over the site's security headers and HSTS, and a header the path removes is removed even if the site sets it. The tab marks a response header that replaces one of the site's |
| **Timeouts and streaming** (Proxy) | Connect, read and write timeout, stream responses, buffer uploads, keep streams on reload. Empty fields keep the site's values |

- **Order:** paths are sorted automatically, exact paths first, then longer prefixes before shorter ones, so no path can hide another. The table shows that order.
- **Fallback:** the last row, **everything else**, handles requests that match no path: proxy to the site's backend (default), redirect, or respond 404. It is the same setting as Options › Routing › **Requests that match no path**.
- **Access rules come first:** the site's IP filter, password protection, forward auth, compression and upload limit apply to every path. A path can't bypass them.
- **Limits:** up to 50 paths per site. A path starts with `/`, is not `/` alone (that is the fallback), and can't contain `*`, `[`, `]`, `\`, `{` or `}`, spaces, `#`, `?`, control characters, `.` or `..` segments or a `%` without two hex digits after it. It can't start with `//` and has at most 256 characters.
- **Secrets:** request headers on a path can be **Secret** like the site's; they are matched by the path and header name, and need to be entered again when the path gets a backend address it didn't have. The site's own secret request headers are sent only to paths that use the site's backend; paths with another backend don't get them. Turning off HTTPS or the certificate check on a path's backend keeps its secrets, which then cross the network unprotected.
- **Respond is not access control:** a 403 on a path blocks that path at the proxy, but a backend may serve the same content under another form of the path, for example with a trailing `/` after an exact path. Protect content with the site's access rules.

A site without paths gets exactly the Caddy config it had before path routes existed. **Save paths** sends the whole list, and **Reset** drops unsaved changes. If Caddy refuses the result, nothing is saved and the tab says "Caddy rejected the configuration. Nothing was changed." Users without `proxy.update` see the paths read-only, with header values hidden.

Over the API the paths are the `paths` list of `POST /api/v1/proxy/routes` and `PUT /api/v1/proxy/routes/{id}`. A `PUT` without `paths` keeps the stored ones, `[]` removes all. Errors name the field as `paths[<i>].<field>`, `i` being the position in the sorted list.

Over the API the options are the `options` object of `POST /api/v1/proxy/routes` and `PUT /api/v1/proxy/routes/{id}`. An empty object keeps Caddy's defaults. A `PUT` without `options` keeps the stored ones, a `PUT` with `options` replaces them. `GET /api/v1/proxy/routes/{id}/config` returns the generated Caddy config of one site.

## Importing a Caddyfile

**Import Caddyfile** on the **Reverse proxy** page takes an existing Caddyfile. The proxy has to be running, because Caddy itself parses the file. Paste it and click **Analyze**: Dockmesh lists every site with how it maps to a site and its options, and changes nothing until you click **Import**.

Each site comes back as:

| Status | Meaning |
|---|---|
| **ready** | Everything was converted |
| **partial** | Imported, but the list under it names what wasn't, such as `file_server`, path rules, placeholders like `{remote_host}` or an own certificate (the site gets automatic HTTPS instead) |
| **skipped** | Not imported, with the reason, for example a block without `reverse_proxy`, a host that already has a site or an upstream Dockmesh doesn't accept |

What is converted: the hostnames and the `reverse_proxy` upstreams with their load balancing, health check and timeouts, `tls internal` and plain-HTTP sites, `encode`, `request_body` size limits, `basic_auth`, `forward_auth`, `header` and `request_header` set and remove rules, IP filters of the form `@x client_ip …` with `respond @x 403`, and the access log. A block listing several names becomes one site per name, and a `www.` block that only redirects becomes the site's www redirect. Global options aren't imported; the dialog lists them.

Imported sites start **disabled**, so you can check them before they serve traffic.

`import <name>` works for snippets defined earlier in the same Caddyfile; Dockmesh expands them before Caddy sees the file. Refused, so paste that content instead:

- imports of files or globs, and imports with arguments or a block,
- heredocs (`<<`),
- client certificate files (`client_auth`, `trusted_ca_cert_file`, `trusted_leaf_cert_file`, `trust_pool`),
- environment variables (`{$NAME}`).

Because of that check, the word `import` can't appear anywhere else in the file, not even in a comment. The file can be up to 256 KiB.

The API is `POST /api/v1/proxy/import` with `{"caddyfile": "…", "dry_run": true}`; without `dry_run` the sites are created. Importing needs `proxy.create` and is recorded as `proxy.import` in the audit log.

## Caddy version

The **Caddy** tab shows which Caddy version runs and the versions tested with your Dockmesh release, each pinned by digest. **Switch** replaces the container with the chosen version; sites are briefly unavailable. If Caddy doesn't come up with the current config, Dockmesh starts the previous version again and reports the switch as failed. **Go back** returns to the version before the last switch, whose image is kept until the next switch. The proxy has to be running to switch. Choosing a version yourself sets [image updates](#automatic-image-updates) to **Pinned**, so the version stays until you change it. **Go back** after an automatic update also skips that image on this server for good.

Without a chosen version and before the first [image update](#automatic-image-updates), the proxy follows the default of each Dockmesh release: on the first start after an upgrade that changes the default, the container is replaced with the new version and sites are briefly unavailable. A chosen version that the new release no longer ships falls back to the default as well. When a newer default is available, the page header shows "*version* recommended", and the version also appears on the **Updates** page (see [Image updates](./image-updates.md)).

With `DOCKMESH_PROXY_IMAGE` set in the server environment, Dockmesh runs that image and the version can't be changed here. Such a custom image (for example one you built with xcaddy) is never updated by Dockmesh.

The API is `GET` and `PUT /api/v1/proxy/version` (`{"version": "2.11.6"}`) and `POST /api/v1/proxy/version/rollback`. A failed switch returns `502`.

## Automatic image updates

Caddy security fixes reach the proxy without a Dockmesh release. Each Dockmesh release pins a Caddy **track** (`2.11.x`); new patch releases inside that track arrive through a small **channel manifest** that names the image digest every server should run. Dockmesh never follows registry tags. A new track (2.12) needs a Dockmesh release.

New images are built and tested before they are published, run in a `canary` channel first and only then move to `stable`, which servers follow.

**What Dockmesh checks before it switches**

- **Signature.** The manifest is signed keyless with Sigstore by the release workflow of [Dockmesh/caddy](https://github.com/Dockmesh/caddy). Dockmesh accepts only the identity `https://github.com/Dockmesh/caddy/.github/workflows/release.yml@refs/heads/main` with issuer `https://token.actions.githubusercontent.com`. The signature bundle (certificate and transparency log proof) is verified offline against a trusted root shipped with Dockmesh, so a check doesn't contact Sigstore. Anything that doesn't verify changes nothing: the proxy stays on its current image and admins get a notice.
- **No rollback to old manifests.** Every manifest has a serial that only rises. Dockmesh never accepts a serial below the highest it has seen, and each release ships a minimum serial, so a new install doesn't accept an old manifest either.
- **No action on an expired manifest.** A manifest is valid for 7 days and is signed again every day. Dockmesh doesn't act on an expired one (one day of clock difference is tolerated). After 7 days without a valid manifest, admins get the notice "proxy image updates could not be checked for 7 days".

**Staged rollout.** Each server derives a fixed number from 0 to 99 from its install ID and the image digest. The manifest carries a rollout percentage that rises over a day (faster for security fixes), and a server updates once its number is below it. The **Caddy** tab shows whether this server's turn has come.

**Route check and rollback.** After a switch Dockmesh checks that Caddy took the config and then checks the sites of this install: the TLS handshake with a certificate valid for the site and whether the upstream answers without a server error, as it did before the switch (up to 25 sites). If a site that worked before fails, Dockmesh goes back to the previous image, skips the new digest on this server for good and tells admins with a notice. An image that can't be pulled is not skipped; the next check tries again.

**Kill switch.** If a published image turns out to be bad, `stable` is set back to the previous digest and the bad one is withdrawn. Servers in automatic mode that run it move back on their next check, whatever their rollout number, even to an image they skipped before. While a server runs a withdrawn image, admins get a warning notice in every mode.

### Modes

| Mode | What happens |
|---|---|
| **Automatic** (default) | Dockmesh installs new images of the track on its own when this server's turn in the rollout comes |
| **Notify only** | Admins get a notice when a new image is available; **Update now** installs it |
| **Pinned** | The current image stays until you change it |

Change the mode on **Reverse proxy › Caddy** under **Image updates**, or in the reverse proxy step of the setup wizard. Dockmesh checks every 6 hours; **Check now** checks at once (in automatic mode it may switch right away). **Update now** ignores the rollout percentage but not the signature and expiry checks; it also installs a digest this server skipped after a failed switch and takes it off the skip list.

### Existing installs

An upgrade to this version doesn't change the proxy by itself: it keeps the official `caddy` image it runs, and the Dockmesh-built image with DNS provider modules is only used once you add a [DNS provider](#dns-challenge-dns-01). From 10 minutes after the start the proxy follows the manifest's track of the official image (`2.11.x`) in automatic mode, so it updates to newer 2.11 patch releases as they are rolled out. Set the mode to **Notify only** or **Pinned** to decide yourself.

### Where switches show up

Every switch and every rollback is written to the [audit log](./audit-log.md) as `proxy.image_update` and `proxy.image_rollback` and shows as a notice.

### Verify an image yourself

The manifest and its signature bundle are public:

- `https://github.com/Dockmesh/caddy/releases/download/channel/channel.json`
- `https://github.com/Dockmesh/caddy/releases/download/channel/channel.json.sigstore.json`

```sh
cosign verify-blob channel.json \
  --bundle channel.json.sigstore.json \
  --certificate-identity https://github.com/Dockmesh/caddy/.github/workflows/release.yml@refs/heads/main \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
```

Then check that `expires_at` is in the future. Images of `ghcr.io/dockmesh/caddy` are signed with the same identity:

```sh
cosign verify ghcr.io/dockmesh/caddy@sha256:<digest> \
  --certificate-identity https://github.com/Dockmesh/caddy/.github/workflows/release.yml@refs/heads/main \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
```

The official `caddy` image isn't signed by Dockmesh; the signed manifest pins its digest.

The API is `GET` and `PUT /api/v1/proxy/image-updates` (`{"mode": "automatic" | "notify" | "pinned"}`), `POST /api/v1/proxy/image-updates/check` and `POST /api/v1/proxy/image-updates/apply` (`{"digest": "sha256:…"}`). A failed update that was rolled back returns `502`.

## Proxy settings

The **Caddy** tab also holds the proxy-wide settings (`PUT /api/v1/proxy/settings`):

| Setting | API field | Values |
|---|---|---|
| **Certificate contact** | `acme_email` | Email the certificate authority uses for expiry warnings. Optional, required for ZeroSSL |
| **Certificate authority** | `acme_ca` | Let's Encrypt (empty), `letsencrypt_staging` for tests (browsers don't trust these certificates), or `zerossl` |
| **Trusted proxies** | `trusted_proxies` | `cloudflare` trusts Cloudflare's published edge ranges, so IP filters and logs see the visitor's address. Only enable it when all traffic comes through Cloudflare |

Switching versions and changing settings need `proxy.update` and are recorded in the audit log. Users without it see the certificate contact with its local part hidden.

## TLS modes

| Mode | Label in the UI | Behaviour |
|---|---|---|
| `auto` | **Let's Encrypt** | Caddy obtains a certificate over ACME from the configured certificate authority. The hostname must resolve to this server and port 80 must be reachable from the internet. |
| `internal` | **Internal CA** | Caddy issues a certificate from its own local CA. Browsers warn until they trust Caddy's root. |
| `none` | **HTTP only** | Served over plain HTTP on port 80, without a certificate or an HTTPS redirect. |
| `dns` | **DNS challenge** | Caddy proves control of the name with a TXT record set through a [DNS provider](#dns-challenge-dns-01). The server needs no open port 80, the name doesn't have to resolve to it yet, and wildcard names (`*.example.com`) work. |
| `own` | **Own certificate** | The site is served with a [certificate you uploaded](#own-certificates), for example from your internal CA or a bought one. Caddy doesn't request or renew it. |

## DNS challenge (DNS-01)

With the DNS challenge Caddy creates a short-lived `_acme-challenge` TXT record through your DNS provider's API instead of answering on port 80. Use it for servers that aren't reachable from the internet, for names that point elsewhere (a load balancer, a split-horizon DNS) and for wildcard certificates.

Add a provider under **Reverse proxy › DNS providers**, then choose **DNS challenge** and the provider as TLS mode of a site. Dockmesh has guided forms for:

| Provider | Credential with the least rights it needs |
|---|---|
| **Cloudflare** | An API token (My Profile › API Tokens › Create token) with *Zone › DNS › Edit* and *Zone › Zone › Read*, limited to the one zone under *Zone Resources*. Not the Global API Key. |
| **Google Cloud DNS** | A service account with a custom role on the project that holds only `dns.changes.create`, `dns.changes.get`, `dns.managedZones.list`, `dns.resourceRecordSets.create`, `dns.resourceRecordSets.delete`, `dns.resourceRecordSets.list` and `dns.resourceRecordSets.update`, instead of `roles/dns.admin`. Paste its JSON key. |
| **Amazon Route 53** | An IAM user whose policy allows `route53:ChangeResourceRecordSets` and `route53:ListResourceRecordSets` on `arn:aws:route53:::hostedzone/<zone id>`, `route53:GetChange` on `arn:aws:route53:::change/*` and `route53:ListHostedZonesByName` on `*`. Set the hosted zone ID when the policy can't list zones. |
| **Hetzner** | An API token with *Read & Write* of the Hetzner Console project that holds the zone. Hetzner tokens can manage everything in their project, so keep the DNS zone in a project of its own. |
| **OVHcloud** | A service account (OAuth2 client ID and secret) whose IAM policy allows only the DNS zone; see [OVHcloud service account](#ovhcloud-service-account). An existing application key with a consumer key limited to `/domain/zone/<your zone>/*` still works. |
| **DuckDNS** | The account token from duckdns.org. DuckDNS has no narrower token: it can change every name of the account. |

**Test connection** calls the provider's API with the credential and, when you enter the zone, checks that the zone is reachable. For Cloudflare the test warns in yellow when the token can do more than DNS on that zone, for example when it reaches other zones or can read API tokens. For DuckDNS the test clears the TXT record of the name, which only the challenge uses. For an OVHcloud service account the test signs in, checks the zone and warns when the account reaches other zones or can read your OVHcloud account. For an OVHcloud application key the test only checks that the endpoint answers; a wrong key shows up under **Activity** when Caddy requests the certificate.

**How credentials are kept**

- Stored encrypted with the server's secrets key (age), like registry passwords. After saving they are never shown again: the form shows *set · last changed by … on …*, and **Replace** stores a new value.
- Caddy gets them as files: Dockmesh writes each value to `proxy-secrets/` next to the database (readable only by Dockmesh's user) and mounts that directory read-only into the proxy container at `/run/secrets/dockmesh`. The Caddy config only references them as `{file./run/secrets/dockmesh/…}`, so they are neither environment variables of the container nor part of the config Caddy's admin API returns.
- Managing DNS providers needs the permission `proxy.dns.manage` (the extra **Manage DNS credentials and certificate keys of the proxy**). Admins have it; editing sites (`proxy.update`) doesn't include it, but site editors can pick an existing provider. Every change and every test is in the [audit log](./audit-log.md) as `proxy.dns_provider_create`, `proxy.dns_provider_update`, `proxy.dns_provider_delete` and `proxy.dns_provider_test`, with the names of the changed secret fields but never their values.
- An optional **expiry date** per credential raises a notice 14 days before it. A provider that sites still use can't be deleted.

**Wildcard certificates.** List wildcards such as `*.example.com` under **Wildcard certificates** of a provider. Caddy obtains one certificate per wildcard by DNS challenge, and every site directly under it (`app.example.com`, also with TLS mode Let's Encrypt) uses that certificate instead of getting its own. A site with the host `*.example.com` serves all names under it from one upstream; it needs TLS mode **DNS challenge** or an [uploaded](#own-certificates) wildcard certificate.

**Split-horizon DNS.** Caddy waits until it sees the TXT record before it asks the certificate authority. If the server's own DNS answers with internal records for your zone, enter public resolvers (for example `1.1.1.1` and `8.8.8.8`) under **Resolvers**.

**The proxy image.** The official Caddy image has no DNS provider modules. Adding the first DNS provider moves the proxy to Dockmesh's build `ghcr.io/dockmesh/caddy` (Caddy plus the six provider modules) through the same checked switch as an [image update](#automatic-image-updates): the container is replaced once, and the switch is rolled back if Caddy doesn't take the config or a site stops answering. From then on the proxy follows the update channel of that image. Version switches to the official image are refused while DNS providers exist. Installs that never add a DNS provider keep the official image. With a [custom image](#other-dns-providers) (the setting or `DOCKMESH_PROXY_IMAGE`), Dockmesh doesn't change the image: it must contain the modules of the providers you use, and the credential files are mounted into it.

Keep the `dockmesh-caddy-data` volume: it holds the certificates and the ACME account, and losing it means new certificates for every site, which runs into the certificate authority's rate limits quickly.

The API is `GET` and `POST /api/v1/proxy/dns-providers`, `PUT` and `DELETE /api/v1/proxy/dns-providers/{id}` and `POST /api/v1/proxy/dns-providers/test`. Secret fields go in `secrets`; on `PUT` an empty value keeps the stored one. A site uses a provider with `"tls_mode": "dns"` and `"options": {"https": {"dns_provider": <id>}}`.

### OVHcloud service account

Sign-in method **Service account (OAuth2)** is the default for OVHcloud:

1. In the OVHcloud Control Panel open **Identity and Access Management › Service accounts** (or call `POST /me/api/oauth2/client` with `"flow": "CLIENT_CREDENTIALS"`) and create a service account. Copy the client secret right away; OVHcloud doesn't show it again.
2. Under **Identity and Access Management › Policies** create a policy with the service account as identity, the DNS zone (`domain/zone` resource of your zone) as the only resource, and only the actions `dnsZone:apiovh:record/get`, `dnsZone:apiovh:record/create`, `dnsZone:apiovh:record/delete` and `dnsZone:apiovh:refresh`.
3. In Dockmesh enter the endpoint (`ovh-eu`, `ovh-ca` or `ovh-us`), the client ID and the client secret, and the zone for **Test connection**.

Sign-in method **Application key (existing accounts)** keeps working for an application key, application secret and consumer key you already have. OVHcloud signs those requests with SHA-1 over the secret, and Dockmesh can't test them; new setups should use a service account. Service accounts need a current `ghcr.io/dockmesh/caddy` image; with an older one saving is refused and the message says so.

### Other DNS providers

Providers without a guided form work through a Caddy image you build yourself with their [caddy-dns](https://github.com/caddy-dns) module:

1. Build the image with xcaddy, starting from the official Caddy builder, for example for Porkbun:

   ```dockerfile
   FROM caddy:2.11-builder AS build
   RUN xcaddy build --with github.com/caddy-dns/porkbun
   FROM caddy:2.11
   COPY --from=build /usr/bin/caddy /usr/bin/caddy
   ```

   Push it to a registry the server can pull without credentials, or build it on the server itself. Add the modules of every guided provider you also use (`github.com/caddy-dns/cloudflare`, …), because the proxy runs only this one image.
2. Under **Reverse proxy › Caddy › Custom image** enter the image and choose **Use image**. The switch is checked like an image update: the new container must load the config and the sites must keep answering, otherwise the old image runs again. Dockmesh never updates a custom image; **Back to Dockmesh's images** returns to the image Dockmesh manages.

   The image gets the files of every DNS credential and uploaded private key, so Dockmesh pins it: it keeps the digest the tag has at that moment, or the image ID of an image built on the server, and runs only that one, also when the proxy container is created again. To move to a newer image under the same tag, pull or build it on the server and choose **Use image** again. If you delete an image built on the server, build it and set it again; Dockmesh doesn't run another one in its place. So that Docker keeps the image after its tag moved on, Dockmesh adds the tag `dockmesh-proxy-custom:<id>` and removes it once the proxy runs another image.
3. Add a DNS provider of type **Other provider (custom image)**: the module name (`porkbun` for `dns.providers.porkbun`) and the module's settings as JSON, without `"name"`. Never put credentials into the settings: write `{secret}`, `{secret_2}` and `{secret_3}` where they go and enter them under **Secret**, **Second secret** and **Third secret**. They are stored encrypted and reach Caddy as files like the guided providers' tokens:

   ```json
   {"api_key": "{secret}", "api_secret_key": "{secret_2}"}
   ```

   Changing the module or the settings later needs the secrets again, so stored credentials can't be sent somewhere else.

Dockmesh checks that the running image has the module when you save and when you **Test connection**; it can't test the credential itself. Other Caddy placeholders (`{env.…}`, `{file.…}`) are refused in the settings. Setting the custom image needs both `proxy.dns.manage` and `proxy.certs.manage`, because the image gets the credential and key files mounted; it is audited as `proxy.custom_image_update`. It can't be cleared while providers of this type exist. `DOCKMESH_PROXY_IMAGE` takes precedence over the setting.

## Own certificates

Upload a certificate when the site's certificate comes from somewhere else: an internal CA of your company or homelab (step-ca, Active Directory Certificate Services, an OpenSSL CA) or a certificate you bought. Upload it under **Reverse proxy › Certificates › Upload certificate**, then choose **Own certificate** and the certificate as TLS mode of a site. One certificate can serve several sites, for example a wildcard `*.example.com`.

Paste or load two PEM files:

- **Certificate:** your certificate first, then the intermediate certificates of the CA in order. For a private CA whose root this server doesn't trust, add the root certificate at the end.
- **Private key:** the unencrypted key in PEM (`BEGIN PRIVATE KEY`, `BEGIN RSA PRIVATE KEY` or `BEGIN EC PRIVATE KEY`). Remove a passphrase first, e.g. `openssl pkey -in key.pem -out key-plain.pem`.

Dockmesh checks the upload and refuses it with the reason when:

- the key doesn't belong to the certificate, is protected by a passphrase or is an RSA key under 2048 bits;
- the certificate has expired or isn't valid yet, names no DNS names (browsers ignore the common name alone) or isn't meant for servers;
- the chain is incomplete: it must lead from your certificate to a root the server trusts (its system CA store) or to a root certificate included in the upload. A self-signed certificate is accepted as it is.

When you pick it for a site, the certificate must cover the site's host and, with the www redirect on, its `www.` name.

**How the key is kept**

- Stored encrypted with the server's secrets key (age), like DNS credentials, and never shown again: the list shows *set · last changed by … on …*.
- Caddy gets the certificate and the key as files in `proxy-secrets/` (readable only by Dockmesh's user), mounted read-only into the proxy container at `/run/secrets/dockmesh`. The Caddy config only names the file paths, so the key is neither in the config Caddy's admin API returns nor in an environment variable.
- The first uploaded certificate adds that mount to the proxy container, so the container is replaced once (a few seconds without the proxy); removing the last one takes the mount away again. The image doesn't change: the official Caddy image can serve uploaded certificates.
- Uploading, replacing and deleting needs the permission `proxy.certs.manage` (the extra **Manage DNS credentials and certificate keys of the proxy**). Admins have it; site editors can pick an uploaded certificate for a site. Changes are in the [audit log](./audit-log.md) as `proxy.certificate_create`, `proxy.certificate_update` and `proxy.certificate_delete`, with the names, issuer, expiry and fingerprint of the certificate, never the key.

**Renewal.** Caddy doesn't renew an uploaded certificate. Dockmesh raises a notice 14 days before it expires and a critical one once it has. Get the renewed certificate from your CA and use **Replace**: paste the new certificate and, if the CA issued it for a new key, the new key; without a new key the stored one is used and must match. The replacement must still cover every site using the certificate. A certificate that sites use can't be deleted.

Sites with other TLS modes keep their own certificates when an uploaded wildcard covers their name: Caddy still requests theirs. Until it has one (a new site, or while requests fail), Caddy answers that name with the uploaded wildcard. A certificate that names a site's host exactly can only be used while that site is set to **Own certificate** too; Dockmesh refuses the combination either way round, because Caddy would choose freely between the two certificates.

Anyone who may edit sites can serve an uploaded certificate on any name it covers, with an upstream of their choice. For a wildcard from your internal CA that is a certificate your clients trust for every name under it, so keep that in mind when you give out `proxy.update`.

The API is `GET` and `POST /api/v1/proxy/certificates` and `PUT` and `DELETE /api/v1/proxy/certificates/{id}` with `name`, `certificate` and `private_key`; on `PUT` empty fields keep the stored values. A site uses a certificate with `"tls_mode": "own"` and `"options": {"https": {"certificate": <id>}}`.

## Certificates and activity

The **Certificates** tab lists the HTTPS sites with issuer, days until expiry and a status: **valid**, **renew soon** (less than 14 days left, which means a renewal hasn't worked yet), **not served** (the name may not point to this server yet, or Caddy is still getting the certificate) or **site off**. Dockmesh reads the certificate by opening a TLS connection to each site on port 443, a few at a time in the background, and reuses the result for 15 minutes. The server looks the name up in its own DNS, so a site whose name only resolves on your clients (a hosts-file entry, a local DNS the server doesn't use) stays **not served** although Caddy serves it. Caddy renews certificates about 30 days before they expire, except [uploaded ones](#own-certificates).

Expiring certificates also show up elsewhere:

- **Needs attention** on the overview and under **Activity** lists certificates that expire within 30 days (critical within 7 days). See [Monitoring](./monitoring.md#needs-attention).
- A built-in alert rule notifies when a certificate expires within 14 days. See [Alerts](./alerts.md).

The **Activity** tab merges certificate events (obtained, renewed, failed) from Caddy's log with the sites created in the last 7 days. Certificate events are kept in memory, the last 200 since Caddy started; for the full log run `docker logs dockmesh-proxy`.

The site page shows requests, p95 latency and 5xx errors for the site, from Caddy's per-host HTTP metrics, which Dockmesh turns on in the config it pushes. The figures start when the site gets traffic.

## Using your own proxy instead

Leave the proxy disabled, publish your services' ports in `compose.yaml` bound to loopback (`127.0.0.1:<port>:<port>`) when your proxy runs on the same host, and point your proxy at them. Dockmesh doesn't need to know about it.

See also [Ports](../reference/ports.md) and [Security hardening](../operations/hardening.md).
