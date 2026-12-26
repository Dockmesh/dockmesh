Make a backup before you update and keep it until 0.7.0 is final: going back to 0.6 needs the database from before the update. **Update now** and the installer write a copy, `dockmesh.db.pre-update.bak`, but the next update replaces it, also one to the next candidate, so copy it somewhere else. Changes made after the update are lost when you go back.

New in 0.7.0: deploys with Docker Compose's own engine, Docker Swarm out of preview, wildcard and own certificates for the reverse proxy, sites on agent hosts, and image update checks for every host. Please test above all:

- the update from 0.6.5 of the server and the agents, with your own stacks
- **Check before switching** on a host's Maintenance tab, then a switch to Compose and a deploy of your stacks
- `.env` files with quotes, comments or `$`, and stacks with `env_file`
- reverse proxy sites that point at a container on an agent host, and certificates by DNS challenge
- Swarm: networks, secrets and configs, workers, backup and restore

Report problems at https://github.com/Dockmesh/dockmesh/issues with the version you updated from.
