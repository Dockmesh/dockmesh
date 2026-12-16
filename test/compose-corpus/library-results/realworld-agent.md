# Compose corpus: realworld

docker compose 5.7.0 against Dockmesh dev (host 5c8a6cea-02cf-435f-a269-da7c3f3c5f1c) on Docker 29.10.2, 2026-12-15T23:49:23Z.

PASS 21, FAIL 1, INCONCLUSIVE 0, SKIPPED 0: not as listed or not every case was compared, see the report

## Cases

| Case | Status | Result |
|---|---|---|
| adguard | PASS | 0 new gaps, 0 known gaps, 0 intended differences, 1 listed differences that no longer occur |
| audiobookshelf | PASS | 0 new gaps, 0 known gaps, 0 intended differences |
| dozzle | PASS | 0 new gaps, 0 known gaps, 0 intended differences |
| freshrss | PASS | 0 new gaps, 0 known gaps, 0 intended differences, 1 listed differences that no longer occur |
| gitea | PASS | 0 new gaps, 0 known gaps, 0 intended differences |
| home-assistant | PASS | 0 new gaps, 0 known gaps, 0 intended differences, 1 listed differences that no longer occur |
| jellyfin | PASS | 0 new gaps, 0 known gaps, 0 intended differences, 1 listed differences that no longer occur |
| linkding | PASS | 0 new gaps, 0 known gaps, 0 intended differences |
| mealie | PASS | 0 new gaps, 0 known gaps, 0 intended differences, 3 listed differences that no longer occur |
| miniflux | FAIL | 1 new gaps, 0 known gaps, 0 intended differences |
| monitoring | PASS | 0 new gaps, 0 known gaps, 0 intended differences, 5 listed differences that no longer occur |
| mosquitto | PASS | 0 new gaps, 0 known gaps, 0 intended differences, 1 listed differences that no longer occur |
| nextcloud | PASS | 0 new gaps, 0 known gaps, 0 intended differences |
| nginx | PASS | 0 new gaps, 0 known gaps, 0 intended differences, 1 listed differences that no longer occur |
| nginx-proxy-manager | PASS | 0 new gaps, 0 known gaps, 0 intended differences |
| postgres-adminer | PASS | 0 new gaps, 0 known gaps, 0 intended differences, 2 listed differences that no longer occur |
| syncthing | PASS | 0 new gaps, 0 known gaps, 0 intended differences |
| traefik | PASS | 0 new gaps, 0 known gaps, 0 intended differences, 1 listed differences that no longer occur |
| uptime-kuma | PASS | 0 new gaps, 0 known gaps, 0 intended differences |
| vaultwarden | PASS | 0 new gaps, 0 known gaps, 0 intended differences |
| vpn-gateway | PASS | 0 new gaps, 0 known gaps, 0 intended differences, 3 listed differences that no longer occur |
| wordpress | PASS | 0 new gaps, 0 known gaps, 0 intended differences |

## Fields with differences

Cases that don't set a field are left out: it does not apply there.

| Field | Gap | Intended | Equal |
|---|---|---|---|
| networks.aliases | miniflux |  | adguard, audiobookshelf, dozzle, freshrss, gitea, home-assistant, jellyfin, linkding, mealie, monitoring, mosquitto, nextcloud, nginx, nginx-proxy-manager, postgres-adminer, syncthing, traefik, uptime-kuma, vaultwarden, vpn-gateway, wordpress |

Equal in every case that sets them (number of cases): HostConfig.MaskedPaths (21), HostConfig.ReadonlyPaths (21), behaviour (22), cap_add (2), cgroup (22), command (17), deploy (22), devices (1), dns (1), entrypoint (20), environment (22), expose (22), extra_hosts (1), healthcheck.interval (13), healthcheck.retries (11), healthcheck.startperiod (6), healthcheck.test (14), healthcheck.timeout (12), hostname (3), image (22), init (1), ipc (22), labels (20), logging (22), mem_limit (2), memswap_limit (2), name (22), network_mode (1), networks (22), pid (1), platform image (22), ports (21), privileged (1), read_only (1), replicas (22), restart (22), runtime (22), security_opt (3), shm_size (22), start_order (9), state (22), stop_grace_period (1), stop_signal (6), sysctls (1), tmpfs (1), top-level networks.driver (22), top-level networks.enable_ipv4 (22), top-level networks.name (22), top-level volumes.driver (17), top-level volumes.name (17), user (4), volumes (21), volumes.propagation (1), working_dir (20).

## Differences

### adguard

AdGuard Home with DNS ports and capabilities


Listed, but no longer different: adguard / service adguardhome / dns

### freshrss

FreshRSS with log limits


Listed, but no longer different: freshrss / service freshrss / logging

### home-assistant

Home Assistant privileged with the host's D-Bus and time


Listed, but no longer different: home-assistant / service homeassistant / stop_grace_period

### jellyfin

Jellyfin with extra hosts and a read-only media mount


Listed, but no longer different: jellyfin / service jellyfin / extra_hosts

### mealie

Mealie with a memory limit under deploy


Listed, but no longer different: mealie / case / behaviour[the memory limit applies]

Listed, but no longer different: mealie / service mealie / mem_limit

Listed, but no longer different: mealie / service mealie / memswap_limit

### miniflux

Miniflux with Postgres and the healthcheck of the application

| Object | Field | docker compose | Dockmesh | Class | Announced |
|---|---|---|---|---|---|
| service db | networks[default].aliases | ["db"] | (not set) | **new gap** | no |

### monitoring

Prometheus, node exporter and Grafana with host mounts


Listed, but no longer different: monitoring / case / behaviour[Grafana has its memory limit]

Listed, but no longer different: monitoring / service grafana / mem_limit

Listed, but no longer different: monitoring / service grafana / memswap_limit

Listed, but no longer different: monitoring / service node-exporter / pid

Listed, but no longer different: monitoring / service node-exporter / security_opt

### mosquitto

an MQTT broker with a client that waits for a message


Listed, but no longer different: mosquitto / service subscriber / init

### nginx

a web server with a read-only root and tmpfs directories


Listed, but no longer different: nginx / case / deploy

### postgres-adminer

Postgres with tuned shared memory and Adminer


Listed, but no longer different: postgres-adminer / case / behaviour[the database has the configured shared memory]

Listed, but no longer different: postgres-adminer / service db / shm_size

### traefik

Traefik that finds its backend through container labels


Listed, but no longer different: traefik / service traefik / security_opt

### vpn-gateway

a download client in the network of a gateway container, as with gluetun


Listed, but no longer different: vpn-gateway / case / behaviour[the gateway can open a tunnel device]

Listed, but no longer different: vpn-gateway / service gateway / devices

Listed, but no longer different: vpn-gateway / service gateway / sysctls[net.ipv4.conf.all.src_valid_mark]
