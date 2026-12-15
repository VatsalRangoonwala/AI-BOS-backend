#!/usr/bin/env bash
# Verifies checksum, restores a PostgreSQL custom-format dump into an isolated verification database,
# validates schema migrations, core table counts, and ledger invariants, and reports restore duration.
set -euo pipefail

usage() {
  cat <<'EOF'
Usage:
  TARGET_DATABASE_URL="postgres://..." ./scripts/restore-verify.sh <backup-file.dump>
  ./scripts/restore-verify.sh --docker [service] <backup-file.dump> [verify-db-name]

Notes:
  - In host mode, TARGET_DATABASE_URL must point to an empty disposable verification database.
  - In --docker mode, creates and tears down an isolated verification DB (default: aibos_restore_drill).
EOF
}

USE_DOCKER=false
COMPOSE_SERVICE="postgres"
VERIFY_DB="aibos_restore_drill"

if [[ "${1:-}" == "--help" || "${1:-}" == "-h" ]]; then
  usage
  exit 0
fi

if [[ "${1:-}" == "--docker" ]]; then
  USE_DOCKER=true
  shift
  if [[ $# -lt 1 || $# -gt 3 ]]; then
    usage >&2
    exit 1
  fi
  if [[ $# -ge 2 && ! -f "$1" ]]; then
    COMPOSE_SERVICE="$1"
    shift
  fi
  BACKUP_FILE="$1"
  if [[ $# -eq 2 ]]; then
    VERIFY_DB="$2"
  fi
else
  if [[ $# -ne 1 ]]; then
    usage >&2
    exit 1
  fi
  BACKUP_FILE="$1"
  if [[ -z "${TARGET_DATABASE_URL:-}" ]]; then
    echo "error: TARGET_DATABASE_URL is required unless --docker is specified" >&2
    exit 1
  fi
fi

if [[ ! -f "$BACKUP_FILE" ]]; then
  echo "error: backup file not found: $BACKUP_FILE" >&2
  exit 1
fi

if [[ ! "$VERIFY_DB" =~ ^[a-zA-Z0-9_]+$ ]]; then
  echo "error: invalid verify database name: $VERIFY_DB" >&2
  exit 1
fi

if [[ -f "${BACKUP_FILE}.sha256" ]]; then
  echo "Verifying SHA-256 checksum (${BACKUP_FILE}.sha256)..."
  EXPECTED_HASH="$(awk '{print $1}' "${BACKUP_FILE}.sha256")"
  ACTUAL_HASH="$(sha256sum "$BACKUP_FILE" | awk '{print $1}')"
  if [[ "$EXPECTED_HASH" != "$ACTUAL_HASH" ]]; then
    echo "error: SHA-256 checksum mismatch (expected=$EXPECTED_HASH actual=$ACTUAL_HASH)" >&2
    exit 1
  fi
else
  echo "warning: ${BACKUP_FILE}.sha256 not found; skipping checksum verification" >&2
fi

VERIFY_SQL="$(cat <<'SQL'
\set ON_ERROR_STOP on
\pset pager off

SELECT MAX(version_id) AS applied_migration_version
FROM goose_db_version
WHERE is_applied = TRUE;

SELECT table_name, row_count FROM (
  SELECT 'users' AS table_name, COUNT(*) AS row_count FROM users
  UNION ALL SELECT 'businesses', COUNT(*) FROM businesses
  UNION ALL SELECT 'memberships', COUNT(*) FROM memberships
  UNION ALL SELECT 'audit_logs', COUNT(*) FROM audit_logs
  UNION ALL SELECT 'customers', COUNT(*) FROM customers
  UNION ALL SELECT 'products', COUNT(*) FROM products
  UNION ALL SELECT 'inventory_balances', COUNT(*) FROM inventory_balances
  UNION ALL SELECT 'stock_movements', COUNT(*) FROM stock_movements
  UNION ALL SELECT 'orders', COUNT(*) FROM orders
  UNION ALL SELECT 'invoices', COUNT(*) FROM invoices
  UNION ALL SELECT 'payments', COUNT(*) FROM payments
  UNION ALL SELECT 'payment_allocations', COUNT(*) FROM payment_allocations
  UNION ALL SELECT 'outbox_events', COUNT(*) FROM outbox_events
  UNION ALL SELECT 'plans', COUNT(*) FROM plans
  UNION ALL SELECT 'subscriptions', COUNT(*) FROM subscriptions
) counts
ORDER BY table_name;

DO $$
DECLARE
  bad_count BIGINT;
BEGIN
  SELECT COUNT(*) INTO bad_count
  FROM goose_db_version WHERE is_applied = TRUE;
  IF bad_count < 12 THEN
    RAISE EXCEPTION 'expected at least 12 applied migrations, got %', bad_count;
  END IF;

  SELECT COUNT(*) INTO bad_count FROM plans WHERE plan_key IN ('free', 'pro', 'premium');
  IF bad_count < 3 THEN
    RAISE EXCEPTION 'expected seeded free/pro/premium plans, got %', bad_count;
  END IF;

  SELECT COUNT(*) INTO bad_count
  FROM invoices
  WHERE total_minor < 0 OR amount_paid_minor < 0 OR amount_paid_minor > total_minor;
  IF bad_count > 0 THEN
    RAISE EXCEPTION 'invoice amount invariant failed (% rows)', bad_count;
  END IF;

  SELECT COUNT(*) INTO bad_count
  FROM payments
  WHERE amount_minor <= 0 OR allocated_minor < 0 OR allocated_minor > amount_minor;
  IF bad_count > 0 THEN
    RAISE EXCEPTION 'payment allocation invariant failed (% rows)', bad_count;
  END IF;

  SELECT COUNT(*) INTO bad_count
  FROM (
    SELECT p.id, p.allocated_minor, COALESCE(SUM(pa.amount_minor), 0) AS sum_alloc
    FROM payments p
    LEFT JOIN payment_allocations pa ON pa.payment_id = p.id
    GROUP BY p.id, p.allocated_minor
    HAVING p.allocated_minor <> COALESCE(SUM(pa.amount_minor), 0)
  ) mismatches;
  IF bad_count > 0 THEN
    RAISE EXCEPTION 'payment allocation ledger mismatch (% rows)', bad_count;
  END IF;

  SELECT COUNT(*) INTO bad_count
  FROM inventory_balances
  WHERE reserved < 0;
  IF bad_count > 0 THEN
    RAISE EXCEPTION 'negative reserved stock invariant failed (% rows)', bad_count;
  END IF;
END $$;
SQL
)"

START_TS="$(date +%s)"

if [[ "$USE_DOCKER" == "true" ]]; then
  cleanup_docker_db() {
    docker compose exec -T "$COMPOSE_SERVICE" sh -ec "
      psql -U \"\${POSTGRES_USER:-aibos}\" -d postgres -v ON_ERROR_STOP=1 -c \"DROP DATABASE IF EXISTS \\\"${VERIFY_DB}\\\" WITH (FORCE);\"
    " >/dev/null 2>&1 || true
  }
  trap cleanup_docker_db EXIT

  echo "Creating isolated verification DB '${VERIFY_DB}' in '${COMPOSE_SERVICE}'..."
  docker compose exec -T "$COMPOSE_SERVICE" sh -ec "
    psql -U \"\${POSTGRES_USER:-aibos}\" -d postgres -v ON_ERROR_STOP=1 -c \"DROP DATABASE IF EXISTS \\\"${VERIFY_DB}\\\" WITH (FORCE);\"
    psql -U \"\${POSTGRES_USER:-aibos}\" -d postgres -v ON_ERROR_STOP=1 -c \"CREATE DATABASE \\\"${VERIFY_DB}\\\";\"
  "

  echo "Restoring ${BACKUP_FILE} -> ${VERIFY_DB}..."
  docker compose exec -T "$COMPOSE_SERVICE" sh -ec "
    pg_restore -U \"\${POSTGRES_USER:-aibos}\" -d \"${VERIFY_DB}\" --no-owner --no-privileges --exit-on-error
  " < "$BACKUP_FILE"

  echo "Validating migrations, table counts, and ledger invariants..."
  printf '%s\n' "$VERIFY_SQL" | docker compose exec -T "$COMPOSE_SERVICE" sh -ec "
    psql -U \"\${POSTGRES_USER:-aibos}\" -d \"${VERIFY_DB}\" -v ON_ERROR_STOP=1
  "
else
  EXISTING_TABLES="$(psql "$TARGET_DATABASE_URL" -Atqc "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = 'public';")"
  if [[ "$EXISTING_TABLES" != "0" ]]; then
    echo "error: TARGET_DATABASE_URL is not empty (${EXISTING_TABLES} tables in public schema); refusing to overwrite" >&2
    exit 1
  fi

  echo "Restoring ${BACKUP_FILE} -> TARGET_DATABASE_URL..."
  pg_restore --dbname="$TARGET_DATABASE_URL" --no-owner --no-privileges --exit-on-error "$BACKUP_FILE"

  echo "Validating migrations, table counts, and ledger invariants..."
  printf '%s\n' "$VERIFY_SQL" | psql "$TARGET_DATABASE_URL" -v ON_ERROR_STOP=1
fi

ELAPSED="$(( $(date +%s) - START_TS ))"
echo "Restore verification PASSED in ${ELAPSED}s."
