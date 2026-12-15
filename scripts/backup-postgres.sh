#!/usr/bin/env bash
# Creates a compressed PostgreSQL custom-format backup and SHA-256 checksum.
# Works either against DATABASE_URL (using host pg_dump) or against the local Docker Compose postgres container (--docker).
set -euo pipefail

usage() {
  cat <<'EOF'
Usage:
  DATABASE_URL="postgres://..." ./scripts/backup-postgres.sh <output-file.dump>
  ./scripts/backup-postgres.sh --docker [service] <output-file.dump>

Examples:
  DATABASE_URL="postgres://..." ./scripts/backup-postgres.sh ./backups/aibos-20261215.dump
  ./scripts/backup-postgres.sh --docker postgres /dev/shm/aibos-backup.dump
EOF
}

USE_DOCKER=false
COMPOSE_SERVICE="postgres"
if [[ "${1:-}" == "--help" || "${1:-}" == "-h" ]]; then
  usage
  exit 0
fi

if [[ "${1:-}" == "--docker" ]]; then
  USE_DOCKER=true
  shift
  if [[ $# -eq 2 ]]; then
    COMPOSE_SERVICE="$1"
    shift
  fi
fi

if [[ $# -ne 1 ]]; then
  usage >&2
  exit 1
fi

OUT_FILE="$1"
OUT_DIR="$(dirname "$OUT_FILE")"
mkdir -p "$OUT_DIR"

TMP_FILE="${OUT_FILE}.tmp.$$"
trap 'rm -f "$TMP_FILE"' EXIT

START_TS="$(date +%s)"

if [[ "$USE_DOCKER" == "true" ]]; then
  echo "Running pg_dump via docker compose service '${COMPOSE_SERVICE}' -> ${OUT_FILE}"
  docker compose exec -T "$COMPOSE_SERVICE" sh -ec '
    pg_dump -U "${POSTGRES_USER:-aibos}" -d "${POSTGRES_DB:-aibos}" \
      --format=custom --compress=6 --no-owner --no-privileges
  ' > "$TMP_FILE"
else
  if [[ -z "${DATABASE_URL:-}" ]]; then
    echo "error: DATABASE_URL is required unless --docker is specified" >&2
    exit 1
  fi
  echo "Running host pg_dump -> ${OUT_FILE}"
  pg_dump "$DATABASE_URL" --format=custom --compress=6 --no-owner --no-privileges --file "$TMP_FILE"
fi

if [[ ! -s "$TMP_FILE" ]]; then
  echo "error: generated backup file is empty" >&2
  exit 1
fi

mv "$TMP_FILE" "$OUT_FILE"
sha256sum "$OUT_FILE" > "${OUT_FILE}.sha256"

ELAPSED="$(( $(date +%s) - START_TS ))"
BYTES="$(wc -c < "$OUT_FILE" | tr -d ' ')"
echo "Backup complete in ${ELAPSED}s (${BYTES} bytes): ${OUT_FILE}"
echo "Checksum written: ${OUT_FILE}.sha256"
