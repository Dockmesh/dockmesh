# Compose corpus: fixtures

docker compose 5.7.0 against Dockmesh dev (host local) on Docker 29.9.2, 2026-12-15T23:36:46Z.

PASS 37, FAIL 1, INCONCLUSIVE 0, SKIPPED 0: not as listed or not every case was compared, see the report

## Cases

| Case | Status | Result |
|---|---|---|
| build | FAIL | 1 new gaps, 0 known gaps, 0 intended differences, 1 listed differences that no longer occur |
| default-network | PASS | 0 new gaps, 0 known gaps, 0 intended differences |
| depends-on | PASS | 0 new gaps, 0 known gaps, 0 intended differences, 1 listed differences that no longer occur |
| devices | PASS | 0 new gaps, 0 known gaps, 0 intended differences, 3 listed differences that no longer occur |
| env-file | PASS | 0 new gaps, 0 known gaps, 0 intended differences, 1 listed differences that no longer occur |
| env-file-own | PASS | 0 new gaps, 0 known gaps, 0 intended differences |
| env-interpolation | PASS | 0 new gaps, 0 known gaps, 0 intended differences, 9 listed differences that no longer occur |
| extends | PASS | 0 new gaps, 0 known gaps, 0 intended differences, 1 listed differences that no longer occur |
| healthcheck | PASS | 0 new gaps, 0 known gaps, 0 intended differences |
| healthcheck-none | PASS | 0 new gaps, 0 known gaps, 0 intended differences, 1 listed differences that no longer occur |
| hooks | PASS | 0 new gaps, 0 known gaps, 0 intended differences, 1 listed differences that no longer occur |
| hosts-dns | PASS | 0 new gaps, 0 known gaps, 0 intended differences, 7 listed differences that no longer occur |
| include | PASS | 0 new gaps, 0 known gaps, 0 intended differences, 1 listed differences that no longer occur |
| init-stop | PASS | 0 new gaps, 0 known gaps, 0 intended differences, 5 listed differences that no longer occur |
| kernel-limits | PASS | 0 new gaps, 0 known gaps, 0 intended differences, 7 listed differences that no longer occur |
| label-file | PASS | 0 new gaps, 0 known gaps, 0 intended differences, 1 listed differences that no longer occur |
| labels-annotations | PASS | 0 new gaps, 0 known gaps, 0 intended differences, 1 listed differences that no longer occur |
| links-volumes-from | PASS | 0 new gaps, 0 known gaps, 0 intended differences, 5 listed differences that no longer occur |
| logging | PASS | 0 new gaps, 0 known gaps, 0 intended differences, 2 listed differences that no longer occur |
| namespaces | PASS | 0 new gaps, 0 known gaps, 0 intended differences, 8 listed differences that no longer occur |
| network-mode-service | PASS | 0 new gaps, 0 known gaps, 0 intended differences |
| networks | PASS | 0 new gaps, 0 known gaps, 0 intended differences, 5 listed differences that no longer occur |
| networks-ipv6 | PASS | 0 new gaps, 0 known gaps, 0 intended differences, 3 listed differences that no longer occur |
| ports | PASS | 0 new gaps, 0 known gaps, 0 intended differences, 1 listed differences that no longer occur |
| process | PASS | 0 new gaps, 0 known gaps, 0 intended differences |
| profiles | PASS | 0 new gaps, 0 known gaps, 0 intended differences, 1 listed differences that no longer occur |
| profiles-env | PASS | 0 new gaps, 0 known gaps, 0 intended differences, 2 listed differences that no longer occur |
| replicas | PASS | 0 new gaps, 0 known gaps, 0 intended differences, 3 listed differences that no longer occur |
| resources-deploy | PASS | 0 new gaps, 0 known gaps, 0 intended differences, 6 listed differences that no longer occur |
| resources-service | PASS | 0 new gaps, 0 known gaps, 0 intended differences, 12 listed differences that no longer occur |
| restart-policies | PASS | 0 new gaps, 0 known gaps, 0 intended differences, 1 listed differences that no longer occur |
| secrets-configs | PASS | 0 new gaps, 0 known gaps, 0 intended differences, 6 listed differences that no longer occur |
| secrets-configs-inline | PASS | 0 new gaps, 0 known gaps, 0 intended differences, 2 listed differences that no longer occur |
| security | PASS | 0 new gaps, 0 known gaps, 0 intended differences, 6 listed differences that no longer occur |
| tmpfs | PASS | 0 new gaps, 0 known gaps, 0 intended differences, 6 listed differences that no longer occur |
| volumes-bind | PASS | 0 new gaps, 0 known gaps, 0 intended differences, 1 listed differences that no longer occur |
| volumes-named | PASS | 0 new gaps, 0 known gaps, 0 intended differences, 3 listed differences that no longer occur |
| yaml-merge | PASS | 0 new gaps, 0 known gaps, 0 intended differences |

## Fields with differences

Cases that don't set a field are left out: it does not apply there.

| Field | Gap | Intended | Equal |
|---|---|---|---|
| platform image | build |  | default-network, depends-on, devices, env-file, env-file-own, env-interpolation, extends, healthcheck, healthcheck-none, hooks, hosts-dns, include, init-stop, kernel-limits, label-file, labels-annotations, links-volumes-from, logging, namespaces, network-mode-service, networks, networks-ipv6, ports, process, profiles, profiles-env, replicas, resources-deploy, resources-service, restart-policies, secrets-configs, secrets-configs-inline, security, tmpfs, volumes-bind, volumes-named, yaml-merge |

Equal in every case that sets them (number of cases): HostConfig.MaskedPaths (38), HostConfig.ReadonlyPaths (38), annotations (1), behaviour (38), blkio_config.weight (1), cap_add (1), cap_drop (2), cgroup (38), command (38), configs (1), cpu_period (1), cpu_quota (1), cpu_shares (1), cpus (2), cpuset (1), deploy (38), device_cgroup_rules (1), devices (1), dns (1), dns_opt (1), dns_search (1), domainname (1), entrypoint (1), environment (38), expose (3), extra_hosts (1), group_add (1), healthcheck.interval (2), healthcheck.retries (2), healthcheck.startinterval (1), healthcheck.startperiod (1), healthcheck.test (3), healthcheck.timeout (2), hostname (1), image (38), init (2), ipc (38), labels (4), links (1), logging (38), mem_limit (2), mem_reservation (2), memswap_limit (2), name (38), network_mode (1), networks (38), networks.aliases (38), networks.gw_priority (1), networks.ipv4_address (1), networks.mac_address (1), oom_score_adj (1), pid (1), pids_limit (2), ports (3), privileged (1), read_only (1), replicas (38), restart (38), runtime (38), secrets (1), security_opt (2), shm_size (38), start_order (6), state (38), stdin_open (1), stop_grace_period (1), stop_signal (2), sysctls (1), tmpfs (1), top-level networks.attachable (1), top-level networks.driver (38), top-level networks.driver_opts (1), top-level networks.enable_ipv4 (38), top-level networks.enable_ipv6 (1), top-level networks.internal (1), top-level networks.ipam (2), top-level networks.labels (1), top-level networks.name (38), top-level volumes.driver (5), top-level volumes.driver_opts (1), top-level volumes.labels (1), top-level volumes.name (5), tty (1), ulimits (1), user (1), userns_mode (1), uts (1), volumes (7), volumes.mode (1), volumes.nocopy (1), volumes.propagation (1), volumes.size (1), volumes.subpath (1), volumes_from (1), working_dir (1).

## Differences

### build

a service that is built from a Dockerfile next to the file

| Object | Field | docker compose | Dockmesh | Class | Announced |
|---|---|---|---|---|---|
| service app | platform image | "sha256:0b5f945b16bd80ad7d9c01e2a240f125fa91613f5c56ba806766fbcff446681a" | "sha256:beb22198e7cb22988ab8dbc961fa3df1eee65e04a3effe5c249ff67c06f8aec9" | **new gap** | no |

Listed, but no longer different: build / case / deploy

### depends-on

depends_on in the short and long form, with every condition, required and restart


Listed, but no longer different: depends-on / service a-with-restart / init

### devices

host devices and cgroup rules for devices


Listed, but no longer different: devices / case / behaviour[the device exists in the container]

Listed, but no longer different: devices / service app / device_cgroup_rules

Listed, but no longer different: devices / service app / devices

### env-file

env_file in the short and long form, precedence and optional files


Listed, but no longer different: env-file / case / deploy

### env-interpolation

variables of the .env file in every form, and how its values are parsed


Listed, but no longer different: env-interpolation / case / behaviour[the container sees the interpolated values]

Listed, but no longer different: env-interpolation / service app / environment[COMMENTED]

Listed, but no longer different: env-interpolation / service app / environment[ESCAPES]

Listed, but no longer different: env-interpolation / service app / environment[EXPORTED]

Listed, but no longer different: env-interpolation / service app / environment[HASH]

Listed, but no longer different: env-interpolation / service app / environment[MULTILINE]

Listed, but no longer different: env-interpolation / service app / environment[NESTED]

Listed, but no longer different: env-interpolation / service app / environment[QUOTED]

Listed, but no longer different: env-interpolation / service app / environment[SINGLE]

### extends

extends from the same file and another one, with merged maps and lists


Listed, but no longer different: extends / case / deploy

### healthcheck-none

a healthcheck with the test NONE


Listed, but no longer different: healthcheck-none / case / deploy

### hooks

post_start and pre_stop commands


Listed, but no longer different: hooks / case / behaviour[the hook ran]

### hosts-dns

extra_hosts, DNS servers, search domains, host name and domain name


Listed, but no longer different: hosts-dns / case / behaviour[the extra host resolves]

Listed, but no longer different: hosts-dns / service app / dns

Listed, but no longer different: hosts-dns / service app / dns_opt

Listed, but no longer different: hosts-dns / service app / dns_search

Listed, but no longer different: hosts-dns / service app / domainname

Listed, but no longer different: hosts-dns / service app / extra_hosts

Listed, but no longer different: hosts-dns / service mapped / extra_hosts

### include

include of a second file with its own variables, volume and network


Listed, but no longer different: include / case / deploy

### init-stop

init, stop_signal and stop_grace_period


Listed, but no longer different: init-stop / case / behaviour[an init process is PID 1]

Listed, but no longer different: init-stop / service app / init

Listed, but no longer different: init-stop / service app / stop_grace_period

Listed, but no longer different: init-stop / service app / stop_signal

Listed, but no longer different: init-stop / service no-init / stop_grace_period

### kernel-limits

ulimits, sysctls and the size of /dev/shm


Listed, but no longer different: kernel-limits / case / behaviour[the kernel setting applies]

Listed, but no longer different: kernel-limits / case / behaviour[the open file limit applies]

Listed, but no longer different: kernel-limits / service app / shm_size

Listed, but no longer different: kernel-limits / service app / sysctls[net.core.somaxconn]

Listed, but no longer different: kernel-limits / service app / sysctls[net.ipv4.ip_unprivileged_port_start]

Listed, but no longer different: kernel-limits / service app / ulimits

Listed, but no longer different: kernel-limits / service list / sysctls[net.ipv4.tcp_syncookies]

### label-file

labels read from a file


Listed, but no longer different: label-file / case / deploy

### labels-annotations

labels as map and list, and annotations


Listed, but no longer different: labels-annotations / service map / annotations[corpus.note]

### links-volumes-from

links with an alias and volumes_from


Listed, but no longer different: links-volumes-from / case / behaviour[the link alias resolves]

Listed, but no longer different: links-volumes-from / case / behaviour[the other service's volume is mounted]

Listed, but no longer different: links-volumes-from / service reader / links

Listed, but no longer different: links-volumes-from / service reader / volumes[/store]

Listed, but no longer different: links-volumes-from / service reader / volumes_from

### logging

log driver and options per service


Listed, but no longer different: logging / service limited / logging

Listed, but no longer different: logging / service quiet / logging

### namespaces

shared process, IPC and host name namespaces


Listed, but no longer different: namespaces / case / behaviour[the sidecar sees the main process]

Listed, but no longer different: namespaces / service host-pid / cgroup

Listed, but no longer different: namespaces / service host-pid / pid

Listed, but no longer different: namespaces / service host-pid / security_opt

Listed, but no longer different: namespaces / service host-pid / uts

Listed, but no longer different: namespaces / service main / ipc

Listed, but no longer different: namespaces / service sidecar / ipc

Listed, but no longer different: namespaces / service sidecar / pid

### networks

aliases, internal, external and custom networks, IPAM, static addresses and driver options


Listed, but no longer different: networks / case / behaviour[the service has its static address]

Listed, but no longer different: networks / network fixed / ipam[10.213.7.0/24]

Listed, but no longer different: networks / service api / networks[fixed].ipv4_address

Listed, but no longer different: networks / service attached / networks[fixed].mac_address

Listed, but no longer different: networks / service attached / networks[front].gw_priority

### networks-ipv6

a network with IPv6 and its own address range


Listed, but no longer different: networks-ipv6 / case / behaviour[the container has an address of the range]

Listed, but no longer different: networks-ipv6 / network six / enable_ipv6

Listed, but no longer different: networks-ipv6 / network six / ipam[fd00:c0:7b5::/64]

### ports

published ports with addresses, ranges, protocols, a free host port and the long form


Listed, but no longer different: ports / service web / expose

### profiles

services with a profile that nothing activates


Listed, but no longer different: profiles / volume debug-only / exists

### profiles-env

a profile that COMPOSE_PROFILES in the .env file activates


Listed, but no longer different: profiles-env / case / behaviour[the service of the active profile runs]

Listed, but no longer different: profiles-env / service extra / exists

### replicas

the number of containers from deploy.replicas and scale


Listed, but no longer different: replicas / service off / exists

Listed, but no longer different: replicas / service scaled / replicas

Listed, but no longer different: replicas / service workers / replicas

### resources-deploy

limits and reservations under deploy.resources


Listed, but no longer different: resources-deploy / case / behaviour[the memory limit applies]

Listed, but no longer different: resources-deploy / service app / cpus

Listed, but no longer different: resources-deploy / service app / mem_limit

Listed, but no longer different: resources-deploy / service app / mem_reservation

Listed, but no longer different: resources-deploy / service app / memswap_limit

Listed, but no longer different: resources-deploy / service app / pids_limit

### resources-service

CPU, memory and process limits as service keys


Listed, but no longer different: resources-service / case / behaviour[the memory limit applies]

Listed, but no longer different: resources-service / service app / cpu_shares

Listed, but no longer different: resources-service / service app / cpus

Listed, but no longer different: resources-service / service app / cpuset

Listed, but no longer different: resources-service / service app / mem_limit

Listed, but no longer different: resources-service / service app / mem_reservation

Listed, but no longer different: resources-service / service app / memswap_limit

Listed, but no longer different: resources-service / service app / oom_score_adj

Listed, but no longer different: resources-service / service app / pids_limit

Listed, but no longer different: resources-service / service quota / blkio_config.weight

Listed, but no longer different: resources-service / service quota / cpu_period

Listed, but no longer different: resources-service / service quota / cpu_quota

### restart-policies

every restart policy, and deploy.restart_policy


Listed, but no longer different: restart-policies / service deploy-policy / restart

### secrets-configs

file based secrets and configs in the short and long form


Listed, but no longer different: secrets-configs / case / behaviour[the config is readable at its path]

Listed, but no longer different: secrets-configs / case / behaviour[the secret is readable]

Listed, but no longer different: secrets-configs / service app / configs[/etc/corpus/settings.conf]

Listed, but no longer different: secrets-configs / service app / configs[/settings]

Listed, but no longer different: secrets-configs / service app / secrets[/run/secrets/renamed]

Listed, but no longer different: secrets-configs / service app / secrets[/run/secrets/token]

### secrets-configs-inline

secrets and configs from the environment and from inline content


Listed, but no longer different: secrets-configs-inline / case / behaviour[the inline config is interpolated]

Listed, but no longer different: secrets-configs-inline / case / behaviour[the secret holds the variable]

### security

users, groups, capabilities, security options and a read-only root


Listed, but no longer different: security / case / behaviour[the process may not gain privileges]

Listed, but no longer different: security / case / behaviour[the user has the additional group]

Listed, but no longer different: security / service locked / group_add

Listed, but no longer different: security / service locked / security_opt

Listed, but no longer different: security / service open / security_opt

Listed, but no longer different: security / service open / userns_mode

### tmpfs

tmpfs in the short form and as a volume with size and mode


Listed, but no longer different: tmpfs / case / behaviour[every path is a tmpfs]

Listed, but no longer different: tmpfs / case / behaviour[the size limit applies]

Listed, but no longer different: tmpfs / service app / tmpfs[/run]

Listed, but no longer different: tmpfs / service app / tmpfs[/scratch]

Listed, but no longer different: tmpfs / service app / volumes[/cache].mode

Listed, but no longer different: tmpfs / service app / volumes[/cache].size

### volumes-bind

bind mounts of files and directories, relative paths, read-only and bind options


Listed, but no longer different: volumes-bind / service web / volumes[/slave].propagation

### volumes-named

named volumes with a driver, options, labels, nocopy, subpath, and external ones


Listed, but no longer different: volumes-named / case / behaviour[only the subpath is mounted]

Listed, but no longer different: volumes-named / service app / volumes[/etc-nocopy].nocopy

Listed, but no longer different: volumes-named / service sub / volumes[/sub].subpath
