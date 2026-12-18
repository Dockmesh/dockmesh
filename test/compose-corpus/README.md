# Compose corpus

Shows, file by file, where Dockmesh deploys a compose file differently from
`docker compose`. Every case is deployed twice on the same Docker host:

1. with the `docker compose` release pinned in `compose.version`,
2. through the Dockmesh API, the way the UI does it.

Then the results are compared: the options of every container, the networks
and volumes the project created, the start order, and how the case behaves
(its probes).

## Run it

Needs Docker, Go and a built `./dockmesh`.

```bash
make backend-build
test/compose-corpus/get-compose.sh /tmp/docker-compose   # linux/amd64
go run ./test/compose-corpus -dockmesh-bin ./dockmesh -compose /tmp/docker-compose -parallel 4
```

That starts a throwaway Dockmesh, runs the fixtures (about three minutes)
and writes `compose-corpus-report/report.md` and `report.json`. `-only
ports,tmpfs` runs single cases.

`-set realworld` runs popular stacks with their real images. It pulls
several gigabytes, and a few cases need 4 GB of memory (`-skip-large`).
Some mount the Docker socket or the host's root directory, or run
privileged, so run it on a machine that is only for tests.

With `-url` and an API token in `DOCKMESH_TOKEN` it uses a running Dockmesh
instead (`-ca-cert` for a server with its own certificate). It has to run on the Docker host that gets the stacks; `-host` is
that host's ID in Dockmesh and `-stack-dirs` its stacks directory. Cases
with files next to compose.yaml also need `-stacks-root`, the server's
stacks directory on the same machine. Before and after each case the command
deletes the stacks and compose projects named `corpus-dm-<case>` (see
`-prefix`) and `corpus-cc-<case>`, with their volumes.

## Results

| Status | Meaning |
|---|---|
| PASS | Compared; no difference, or only intended ones. |
| FAIL | At least one gap, or one side could not deploy the case. |
| INCONCLUSIVE | Nothing to compare: the case can't be prepared, the Dockmesh API doesn't answer, an image can't be pulled, or a probe fails after `docker compose` too. A pull cut off by the registry (EOF, timeout, rate limit, 5xx) is tried up to five times over about four minutes first; the case's `pull_retries` and the report line say when a case needed that. |
| SKIPPED | Interrupted, out of time (`-limit`), or `-stacks-root` is missing. |

Each difference is either **intended**, when `intended-differences.yaml`
names exactly that case, object and field with a reason, or a **gap**.

`known-gaps.yaml` lists today's gaps of the classic engine, `known-gaps-compose.yaml`
those of the compose engine; `-engine` chooses which one a run is about. They stay FAIL in the report. The
command exits with 0 when the gaps are exactly the listed ones, and with 1
on a new gap, on an entry of either file that no longer occurs, and on a case
that was not compared; 2 means the run itself failed. After closing a gap, take its entries out (`-update-known`
rewrites the list; read the diff before you commit it). Never add an entry
for a gap your own change causes.

"Announced" says whether the deploy told the user about the gap, with an
error or in its list of ignored settings.

## What is compared

`docker inspect` of the first container of each service: everything under `Config` and
`HostConfig`, under the name of the compose key. An option the harness
doesn't know shows up under Docker's own name, so new container options are
not missed. Also the number of containers, name, image, state, mounts and
network attachments, and the main properties of networks and volumes. An
option set to its empty value counts as not set. Not compared, because they have to differ or mean nothing:

- the project name, the project directory, IDs, and labels that docker
  compose or Dockmesh track projects with,
- addresses, subnets and anonymous volume names Docker picks itself;
  addresses in the file are compared,
- the network named in `NetworkMode`: the attached networks are compared one
  by one,
- `AttachStdout` and the like, which only concern the creating client.

Start order comes from Docker's events: for every `depends_on` entry,
whether the service started only after its condition was met.

Only the first deploy of a project is compared, not what a second deploy of
a changed file does.

## Add a case

A directory under `fixtures/` (small, only the pinned busybox image) or `realworld/` (real images, no accounts needed) with:

- `compose.yaml`; images are pinned by digest,
- `case.yaml`: `about`, at least one probe, and optionally `timeout`,
  `networks` and `volumes` that exist before the deploy, `large`,
- `stack.env`, deployed as the project's `.env`; made-up values only,
- any other file of the project. Real-world cases have none, because they
  also run on agents.

Host ports: 181xx for fixtures, 182xx and 183xx for real-world cases, each
used by one case only, on 127.0.0.1 unless the case is about the address.

Some fixtures follow docker/compose's own; see `NOTICE`.
