#!/usr/bin/env bash
# Checks that the deploy archive carries every migration the server will run.
#
# db-migrate in docker-compose.yml mounts ./services/<name>/migrations from the
# server's disk, and those folders only get there through migrations.tar.gz. A
# service missing from the archive is not an obvious failure: Docker creates an
# empty folder, or an old copy stays in place, and the schema falls behind.
#
# Usage: scripts/check-deploy-migrations.sh [migrations.tar.gz]
# Works with bash 3.2.
set -euo pipefail

archive="${1:-migrations.tar.gz}"
case "$archive" in /*) ;; *) archive="$PWD/$archive" ;; esac
cd "$(dirname "$0")/.."

if [ ! -f "$archive" ]; then
  echo "error: archive not found: $archive" >&2
  exit 1
fi

folders=$(sed -n 's|^[[:space:]]*-[[:space:]]*["'\'']\{0,1\}\./\(services/[^/:]*/migrations\)/\{0,1\}:.*|\1|p' docker-compose.yml | sort -u)
if [ -z "$folders" ]; then
  echo "error: no ./services/<name>/migrations mounts found in docker-compose.yml" >&2
  exit 1
fi

listing=$(tar -tzf "$archive" | sed 's|^\./||')
failed=0

for folder in $folders; do
  if [ ! -d "$folder" ]; then
    echo "error: $folder is mounted in docker-compose.yml but does not exist" >&2
    failed=1
    continue
  fi
  total=0
  missing=0
  for file in "$folder"/*.sql; do
    [ -e "$file" ] || continue
    total=$((total + 1))
    # A here-string rather than a pipe: grep -q closing a pipe early would trip
    # pipefail.
    grep -qxF -- "$file" <<<"$listing" || missing=$((missing + 1))
  done
  if [ "$total" -eq 0 ]; then
    echo "error: $folder has no .sql files" >&2
    failed=1
  elif [ "$missing" -gt 0 ]; then
    echo "error: $folder is not fully packaged: $missing of $total .sql files missing from the archive" >&2
    failed=1
  else
    echo "ok: $folder ($total .sql files)"
  fi
done

exit "$failed"
