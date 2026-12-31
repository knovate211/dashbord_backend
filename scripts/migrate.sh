#!/usr/bin/env bash
# scripts/migrate.sh
# Runs database migrations for all services using golang-migrate.
#
# Prerequisites: go install -tags 'postgres' github.com/golang-migrate/migrate/v4/cmd/migrate@latest
#
# Usage:
#   ./scripts/migrate.sh up      # apply all pending migrations
#   ./scripts/migrate.sh down    # rollback last migration
#   ./scripts/migrate.sh status  # show current migration status

set -euo pipefail

DIRECTION="${1:-up}"
DSN="${POSTGRES_DSN:-postgres://skillofide:password@localhost:5432/skillofide?sslmode=disable}"
ROOT="$(dirname "$0")/.."

# Must match the db-migrate service in docker-compose.yml: each service keeps
# its own version table, so the two stay interchangeable.
SERVICES=(
  "user-service:schema_migrations_user"
  "problem-service:schema_migrations_problem"
  "submission-service:schema_migrations_submission"
  "progress-service:schema_migrations_progress"
  "assessment-service:schema_migrations_assessment"
  "api-gateway:schema_migrations_gateway"
)

case "$DSN" in *\?*) SEP="&" ;; *) SEP="?" ;; esac

for entry in "${SERVICES[@]}"; do
  svc="${entry%%:*}"
  table="${entry#*:}"
  MIGRATION_DIR="$ROOT/services/$svc/migrations"
  if [ ! -d "$MIGRATION_DIR" ]; then
    echo "  [skip] No migrations dir for $svc"
    continue
  fi

  echo "  → Running $DIRECTION migrations for $svc..."
  migrate \
    -path "$MIGRATION_DIR" \
    -database "${DSN}${SEP}x-migrations-table=${table}" \
    "$DIRECTION"
done

echo "Migrations complete."
