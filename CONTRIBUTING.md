# Contributing to dockmesh

Thanks for wanting to contribute. This is a short, honest guide so you
don't waste time guessing what we expect.

## Workflow

Everything lands on `main` through a pull request; nobody pushes to it directly.

1. Fork the repo (or create a branch if you have write access) and branch
   from an up-to-date `main`.
2. Make your change, commit, push, and open a PR against `main`.
3. The required checks run on every PR. They must be green before it can
   be merged. A maintainer reviews and merges.
4. PRs are **squash-merged**: the PR title becomes the commit subject on
   `main`, so the individual commits on your branch don't need to be tidy.

### PR titles

Use `area: what`, short and lowercase, no trailing period, no emoji:

```
proxy: fix dark-mode metrics label
stacks: reject compose files without services
ci: add pull request checks
```

Keep the title to about 70 characters. The description becomes the squash
commit on `main`: start with `Fixes #N: <short phrase>` (or `Part of #N`,
`Refs #N`) when there is an issue, then short bullets under **What**,
**Why** and **Tested**, as in the PR template.

### Required checks

`ci-ok` is the one required CI check. It waits for every other job of the
`ci` workflow and passes when each one passed or was skipped; on pull
requests, jobs for areas your change doesn't touch are skipped. Merges go
through a merge queue, which runs everything once more on top of the
current `main`.

| Job | What it runs |
|---|---|
| `changelog` | validates the changelog fragments and that `CHANGELOG.md` matches them; after setting the `no-changelog` label, re-run the failed jobs |
| `migrations` | merged migrations stay unchanged and new ones are timestamped |
| `go test` | `go test -race ./...` in five shards (includes the OpenAPI drift and bundle tests) |
| `integration` | backup targets against real SMB, SFTP, WebDAV and S3 servers |
| `compose corpus` | deploys compose files with docker compose and with Dockmesh and compares them (`test/compose-corpus`) |
| `lint` | golangci-lint (including govet), reporting only issues your change introduces |
| `govulncheck` | known vulnerabilities in code Dockmesh calls; fails when a fixed version exists |
| `web` | `svelte-check`, unit tests (Vitest) and the frontend build |
| `docs and scripts` | the docs and install-script tests, when only those changed |
| `build` | server, agent and `dmctl` for linux and macOS on amd64 and arm64 |
| `licenses` | Go and npm production dependencies must use AGPL-compatible licenses |

CodeQL also scans each PR and its results are required too.

### Changelog

If users will notice your change, add a changelog fragment with
[changie](https://changie.dev):

```bash
go run github.com/miniscruff/changie@v1.26.0 new --kind Fixed --body "What changed, from the user's point of view."
```

Kinds are `Added`, `Changed`, `Fixed`, `Security` and `Upgrade notes`; the
body is one line. An upgrade note also needs an id, a short kebab-case name
that never changes, who has to act (`all` or `admins`), and a `Gate` value.
Before a release the maintainers run an upgrade test that compares an
installation before and after the update. `Gate` lists the ids of the test's
rules that accept your change, separated by spaces
(`Gate="login-notice login-sessions"`), or `none - <reason>` if the update
itself changes nothing. If you don't know the rules, leave `Gate` out and say
in the pull request what you expect to differ; the check stays red until the
review has added them.

```bash
go run github.com/miniscruff/changie@v1.26.0 new --kind "Upgrade notes" --body "Re-save each SFTP backup target." \
  --custom Id=sftp-host-key --custom Audience=admins --custom Gate="none - nothing changes until a target is saved"
```

The fragment lands in `.changes/unreleased/`; commit it
with your change. Don't edit `CHANGELOG.md`, it is generated at release
time (see `RELEASING.md`). The `changelog` check fails without a fragment.
Changes users won't notice (CI, refactoring, tests) get the `no-changelog`
label instead.

### Database migrations

Migrations live in `internal/db/migrations/` and are embedded in the
binary. Name a new one with the current UTC time and a lower-case slug:

```bash
make migration name=add_widget_table
# creates internal/db/migrations/20261101093000_add_widget_table.sql
```

The numbered files (`001_…` to `085_…`) are frozen. CI fails on a new
numbered name, a duplicate version, an empty migration, or an edited,
renamed or removed merged one. On start the
server applies every migration it has not applied yet, in version order,
even when one with an older timestamp arrives after a newer one was
applied (two PRs merged in a different order than they were written).
So migrations in one release must not depend on each other's order. If
one needs another, merge them into one file. Each migration runs in its
own transaction; if it fails, nothing of it is kept and the next start
tries again. Never edit or rename a migration that has been merged.

### Running the checks locally

```bash
# Go: the embed target must exist once, then the tests
mkdir -p cmd/dockmesh/web_dist
go test -race ./...        # -race needs cgo (gcc); drop the flag if you have none

# Frontend
cd web && npm ci && npm run check && npm test && npm run build && cd ..

# Lint
golangci-lint run          # v2.x, as configured in .golangci.yml

# Vulnerabilities in code paths Dockmesh calls
govulncheck ./...
```

`make test` and `make lint` wrap the same commands. The Playwright suite
(`make test-e2e`) builds Dockmesh, starts a throwaway instance and runs
every flow in English and German; run `npx playwright install chromium`
in `web/` once first. It is not part of the required checks. The journeys
in `web/e2e-lab` run against real machines; see the README there.

### Reliable tests

A test that fails at random gets fixed, not repeated: CI has no automatic test
retries, and a weekly run repeats the tests, the Go ones in random order, to
find such tests early. Wait for the event you need (a channel, a poll until
the state is there) or use a fake clock instead of sleeping for a fixed time.
Every test uses its own port (`127.0.0.1:0`), folder (`t.TempDir()`) and fixed
input, and ends the goroutines it started. If a test uses goroutines, timers
or the network, run `go test -race -shuffle=on -count=20` on its package
before you open the PR. Ask first whether the product has the race: if so, fix
it there.

## Translations

UI texts live in `web/messages/en.json` and `de.json` (Paraglide JS).
Add every new text as a key to both files and use it as `m.<key>()`;
`npm test` fails on keys missing in a language, placeholders that differ,
and keys no code uses. Server error messages get a stable code in
`internal/api/handlers/errcodes.go` and an `apierr_<code>` key. German
follows a short glossary: product terms such as Stack, Host, Agent,
Container, Volume and Image stay English, and texts address nobody
directly (no "Sie", no gendering).

## Before you open a PR

1. **Open an issue first** for anything larger than a one-file fix. We
   want to align on scope before you invest hours. Small bug fixes and
   doc typos can go straight to a PR.
2. **Keep the diff tight.** A focused change is easier to review than
   one that also reformats twelve unrelated files.
3. **Commit messages** follow the project style: a short `area: what`
   subject, and a body only when the why isn't obvious. `git log` already
   has plenty of examples.

## License on contributions

By opening a pull request you agree that your work is licensed under
**AGPL-3.0-only**, the same license as the rest of the project. We
don't ask for a CLA. If you can't license your work under AGPL, please
don't open a PR.

## What makes a good PR

- One problem per PR. If you find a second bug while fixing the first,
  open a separate issue or PR — don't bundle.
- Tests for new behaviour, a reproducer test for bug fixes.
- If you touch a handler in `internal/api/handlers/`, update the
  OpenAPI source of its tag in `api/openapi/` in the same commit and run
  `make openapi` to rebuild the bundled spec. CI enforces both via
  `TestOpenAPIDriftAgainstRoutes` and `TestCommittedBundleIsCurrent`.
- If users can see the change (a setting, default, flag, UI label or
  limitation), update the pages under `docs/site/` in the same PR and run
  `go run ./scripts/docscheck`.
- UI changes: run a manual smoke pass before requesting review. Type
  checks and unit tests verify code correctness, not feature correctness.

## What we'll probably push back on

- Adding a config flag nobody asked for. Sensible defaults > endless
  toggles.
- Renaming things for style. We care about clarity, not consistency
  with your preferred convention.
- Re-architecting something without discussing it first. See "open an
  issue first" above.

## Getting help

Stuck during setup? Have a question that isn't a bug? Open a GitHub
Discussion — not an issue. Issues are for actionable work.

Thanks for being here.
