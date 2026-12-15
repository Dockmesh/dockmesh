#!/usr/bin/env bash
# Downloads the docker compose release named in compose.version
# (linux/amd64, checked against the SHA-256 there) to the given path.
set -euo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
out="${1:?usage: get-compose.sh <path>}"
read -r version sha256 < "$here/compose.version"
tmp="$(mktemp "$out.XXXXXX")"
trap 'rm -f "$tmp"' EXIT
curl -fsSL --retry 3 -o "$tmp" "https://github.com/docker/compose/releases/download/$version/docker-compose-linux-x86_64"
echo "$sha256  $tmp" | sha256sum -c - >&2
chmod 755 "$tmp"
mv "$tmp" "$out"
