# End-to-end journeys

Playwright tests that use Dockmesh like a person does, against a real
server, a second machine and real identity providers. Nothing is mocked.
The specs in `web/tests` cover single pages against a throwaway server.

| Journey | What it does |
|---|---|
| `sign-in.spec.ts` | Local account, OIDC, SAML and LDAP from the sign-in page, the role a group maps to, wrong password, disabled providers |
| `agent.spec.ts` | Adds a host, runs the shown command on the machine, finishes the setup, stops and starts the agent |
| `stack.spec.ts` | Creates and deploys an app with `depends_on` and a healthcheck, lists ignored settings, edits and redeploys it |
| `backup.spec.ts` | Creates a backup job, runs it, changes the data, restores and compares the content |

Every test checks the page and what happened outside of it: the app's HTTP
answer, a file in a volume, the state of a container, or for sign-in what the
Dockmesh API answers. It records both with `saw()` and `effect()`, so a report
can show what a pass is based on.

## What it needs

- A Dockmesh server on Linux with Docker. Its own port and the ports 18471
  and 18472 must be reachable.
- A second Linux machine with Docker and no agent. The journey installs one
  and leaves it stopped.
- A shell on both with `sudo` and without a password prompt
- A Keycloak for OIDC and SAML and an LDAP server, each with a user in a
  group that the provider maps to a role
- HTTPS on the server for the SAML sign-in. Over plain HTTP, with Keycloak on
  another host, the test only checks that the page explains this, and marks
  itself as not applicable in the JSON report.
- A disabled OIDC or SAML provider whose name is not part of another one's

Don't use a server you care about. The tests create hosts, stacks and
backup jobs, and remove them again. The backup archive, its target and the
accounts of the provider users stay.

## Running it

Describe the machines in a JSON file. It holds passwords, so keep it out of
the repository.

```json
{
  "baseURL": "https://192.0.2.10:8080",
  "admin": { "username": "admin", "password": "…" },
  "serverShell": ["ssh", "admin@192.0.2.10"],
  "agentShell": ["ssh", "admin@192.0.2.11"],
  "providers": [
    { "kind": "oidc", "slug": "keycloak", "name": "Keycloak", "username": "ann", "password": "…", "role": "operator on everything" },
    { "kind": "saml", "slug": "keycloak-saml", "name": "Keycloak SAML", "username": "ben", "password": "…", "role": "operator on everything" },
    { "kind": "ldap", "slug": "directory", "name": "Directory", "username": "cleo", "password": "…", "role": "operator on everything" }
  ],
  "disabledProviders": [{ "kind": "oidc", "slug": "old-sso", "name": "Old SSO" }]
}
```

`name` is the provider's display name and `role` the text in the Access line
of the user's account page.

```sh
cd web && npm ci && npx playwright install chromium
DOCKMESH_LAB_CONFIG=/path/to/lab.json npm run test:e2e-lab
```

A failed test leaves a screenshot and a trace in `test-results/`. Traces and
error output can contain passwords and session tokens.
