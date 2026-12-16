# Operational runbooks

Short, actionable incident procedures for AI-BOS production and staging operations. Every API response returns `X-Request-Id` and every log line carries `traceId` / `spanId` (when `traceparent` is present) plus `businessId` when scoped to a tenant. Do not dump customer PII, full payment credentials, tokens, or raw prompts into tickets or chat.

---

## 1. Database outage or connection-pool exhaustion

**Signals:** `AIBOSDependencyDown{dependency="postgres"}`, `AIBOSDBPoolSaturation`, `/readyz` returning `503` with `checks.postgres.ok=false`, logs with `database_error`.

1. Inspect `api` and `worker` readiness and metrics:
   - Check `GET /readyz` from the host (`127.0.0.1:8080` or internal network).
   - Compare `aibos_db_pool_acquired_conns` against `aibos_db_pool_max_conns`.
2. Check PostgreSQL health, connections, and blocking locks in managed DB console or via `psql "$DATABASE_URL"`:
   ```sql
   SELECT state, wait_event_type, wait_event, COUNT(*)
   FROM pg_stat_activity
   WHERE datname = current_database()
   GROUP BY 1, 2, 3
   ORDER BY 4 DESC;
   ```
3. Mitigation:
   - Identify long-running or idle-in-transaction backends (`now() - xact_start > interval '30 seconds'`) before scaling up `DB_POOL_MAX`.
   - Ensure total `(api_replicas * DB_POOL_MAX) + (worker_replicas * WORKER_DB_POOL_MAX)` stays safely below PostgreSQL `max_connections` (or PgBouncer pool limit).
   - PostgreSQL is authoritative: do not redirect writes or bypass transactions. If primary failover occurred cleanly, verify `api` and `worker` reconnect and `/readyz` returns `200`.

---

## 2. Redis outage or memory pressure

**Signals:** `AIBOSDependencyDown{dependency="redis"}`, `/readyz` returning `503` with `checks.redis.ok=false`, login/AI rate-limit errors, dashboard cache misses.

1. Redis is non-authoritative (used for analytics cache, rate limiting, and circuit/cooldown coordination). **Never drop PostgreSQL availability on account of Redis data loss.**
2. Check Redis health (`redis-cli -u "$REDIS_URL" PING` or managed console memory/eviction graphs).
3. Mitigation:
   - Verify `maxmemory-policy` is appropriate (avoid out-of-memory failures on rate-limit counters; flush dashboard cache keys safely if stale cache growth triggered memory exhaustion).
   - Rate limiters and caches will warm cleanly once Redis recovers (`ANALYTICS_CACHE_TTL` defaults to `15s`).

---

## 3. Stuck or dead-letter outbox jobs (`outbox_events`)

**Signals:** `AIBOSOutboxDeadLetters`, `AIBOSOutboxBacklogAging`, increasing `aibos_outbox_events_total{outcome="retry"}` or `outcome="dead_letter"`.

1. Inspect queue stats and worker logs (`service="worker"`).
2. List dead-lettered/failed outbox events via SQL or tenant-scoped API:
   - API (owner role): `GET /api/v1/businesses/{businessId}/outbox-events`
   - SQL inspection:
     ```sql
     SELECT id, business_id, event_type, aggregate_id, status, attempts, max_attempts, last_error, next_attempt_at
     FROM outbox_events
     WHERE status IN ('dead_letter', 'pending', 'processing')
     ORDER BY created_at ASC
     LIMIT 50;
     ```
3. Mitigation:
   - Resolve the underlying failure first (e.g., Resend/WhatsApp/S3 outage or invalid template config; do not log PII/payloads).
   - If a worker crashed leaving `processing` rows past lease window, check stale `locked_at` timestamps; `outbox.Worker` reclaims expired leases automatically (`claimStaleAfter`).
   - Replay fixed dead-letter events via `POST /api/v1/businesses/{businessId}/outbox-events/{eventId}/replay`.
   - Scheduled cleanup (`WORKER_CLEANUP_INTERVAL`) prunes only completed/stale records cleanly and preserves dead letters until replayed or explicitly archived.

---

## 4. Email (Resend), WhatsApp Cloud, SMS gateway, or S3/R2 storage outage

**Signals:** `aibos_outbox_events_total{outcome="retry"}` on `invoice.issued` / notification deliveries, elevated `503` on `?format=url` / `?format=pdf` downloads.

1. Confirm provider status externally (Resend / Meta Graph API / configured SMS gateway / Cloudflare R2 or Backblaze B2).
2. Verify configured base URLs and credentials (`RESEND_*`, `WHATSAPP_*`, `SMS_*`, `STORAGE_*`), and confirm TLS egress is healthy from the worker container (`HTTP 5xx` vs TLS/DNS failure).
3. Mitigation:
   - Transient `5xx`/`429` responses retry automatically with exponential backoff in `outbox.Worker`; notifications remain safely persisted in Postgres `outbox_events` and `notification_deliveries`.
   - After upstream recovery, check `AIBOSOutboxDeadLetters` and replay any events that exceeded `max_attempts`.

---

## 5. Razorpay webhook backlog or billing desync

**Signals:** Checkout completed in Razorpay dashboard while tenant still sees `free` / `pending`, or non-`processed` rows in `webhook_events`.

1. Inspect recent webhook outcomes in PostgreSQL (no raw signature headers in logs):
   ```sql
   SELECT id, external_event_id, event_type, status, error_message, received_at, processed_at
   FROM webhook_events
   ORDER BY received_at DESC
   LIMIT 50;
   ```
2. Check API logs for `invalid_webhook_signature` (secret mismatch vs spoofed request) and check worker logs for `subscription reconciliation failed`.
3. Mitigation:
   - Automatic recovery: worker runs `ReconcileSubscriptions` every `SUBSCRIPTION_RECONCILE_INTERVAL` (`5m` default) to sync stale pending checkouts from Razorpay API.
   - Safe manual replay: Razorpay `POST /api/v1/webhooks/razorpay` verifies HMAC over the raw body and deduplicates `external_event_id` in `webhook_events` + guards against out-of-order timestamps (`last_webhook_event_at`). Fixing `RAZORPAY_WEBHOOK_SECRET` and redelivering missed webhooks from Razorpay Dashboard is idempotent.

---

## 6. AI assistant (`Gemini`/`OpenAI`) quota, cost, or error spike

**Signals:** Assistant calls returning degraded fallback or circuit-open errors, elevated SSE latency, unexpected spend spikes.

1. Review structured assistant logs (`service="api"`, `assistant_tool_calls`, `assistant_usage_periods`). **Do not print full prompts or sensitive business records in logs.**
2. Check current provider configuration (`AI_PROVIDER`, `GEMINI_MODEL`, `OPENAI_MODEL`), circuit breaker (`AI_CIRCUIT_BREAKER_THRESHOLD`, `AI_CIRCUIT_BREAKER_COOLDOWN`), and per-user burst limit (`AI_RATE_LIMIT_PER_MINUTE`).
3. Mitigation:
   - If the active upstream model/provider is degraded, switch `AI_PROVIDER` between `gemini` and `openai` (or pin an alternate stable model via `AI_MODEL` / `GEMINI_MODEL` / `OPENAI_MODEL`) and roll the API service.
   - Lower `AI_MONTHLY_COST_CAP_MICROS` or `AI_MONTHLY_ACTION_LIMIT` / plan quotas in `plans` to cap runaway usage immediately without code changes.

---

## 7. Suspected tenant-isolation or authentication security incident

**Priority:** Critical (`P0`). Preserve forensic evidence before mutating state.

1. Scope and containment:
   - Identify affected `business_id`, `user_id`, IP/user-agent, and `requestId` from structured logs and `audit_logs`.
   - Do **not** run destructive deletions against `audit_logs`.
2. Immediate session revocation:
   - Individual user self-revocation: `POST /api/v1/me/sessions/revoke-others` or `DELETE /api/v1/me/sessions/{sessionId}`.
   - Emergency platform-wide or targeted session invalidation in PostgreSQL:
     ```sql
     UPDATE refresh_sessions
     SET revoked_at = NOW()
     WHERE user_id = '<USER_UUID>' AND revoked_at IS NULL;
     ```
   - If signing key compromise is suspected, rotate `JWT_SECRET` immediately (all access tokens become invalid across API replicas once rolled).
3. Root-cause fix & regression test:
   - Add a failing cross-tenant integration test in `test/integration/` before shipping the patch.

---

## 8. Credential and secret rotation

Rotate credentials cleanly without downtime or logging secret values:

1. **JWT signing (`JWT_SECRET`):** Generate a random `>= 32`-byte secret, update secret store, and perform a rolling restart of `api`. Users with valid `refresh_sessions` will seamlessly refresh; active short-lived access tokens (`15m`) are invalidated at rollout.
2. **Metrics scrape token (`METRICS_TOKEN`):** Update secret store alongside Prometheus scrape credentials (`deploy/monitoring/prometheus.yml` secret file) and roll `api` + `worker` + `prometheus`.
3. **Database & Redis (`DATABASE_URL`, `REDIS_URL`):** Create new DB user/credentials or Redis ACL user in managed provider, update secret store, roll `api` & `worker`, verify `/readyz` returns `200`, then revoke the previous credential.
4. **Object storage (`STORAGE_ACCESS_KEY`, `STORAGE_SECRET_KEY`):** Mint secondary key pair in Cloudflare R2 / Backblaze B2, update secret store, roll `api` & `worker`, verify invoice PDF upload + presigned download, then revoke old key.
5. **External webhooks/providers (`RAZORPAY_*`, `RESEND_API_KEY`, `WHATSAPP_ACCESS_TOKEN`, `GEMINI_API_KEY`, `OPENAI_API_KEY`):** Roll key via provider console, update secret store, roll services, verify test webhook/delivery. (Keep temporary grace period during webhook secret swap in Razorpay when rolling.)

---

## 9. Backup, restore drill, and Point-in-Time Recovery (PITR)

1. Automated daily backups + continuous WAL PITR run on managed PostgreSQL; weekly full backups follow `AI-BOS.md` retention.
2. Local / staging monthly drill scripts:
   ```bash
   # Take compressed custom dump + SHA-256 checksum
   DATABASE_URL="$DATABASE_URL" ./scripts/backup-postgres.sh /tmp/aibos.dump

   # Restore into an EMPTY disposable verification DB and assert migration + ledger invariants
   TARGET_DATABASE_URL="$VERIFY_DATABASE_URL" ./scripts/restore-verify.sh /tmp/aibos.dump
   ```
   For Docker Compose local drills: `make backup-drill` (wraps `--docker postgres` and cleans up its temporary `aibos_restore_drill` DB automatically).
3. Latest verified local Docker Compose drill result:
   - Command: `make backup-drill` against `postgres:17-alpine` with all 12 migrations applied and local integration dataset loaded.
   - Result: `backup-postgres.sh` completed in `0s` (`1367863` bytes + `.sha256` verified); `restore-verify.sh` restored cleanly into `aibos_restore_drill`, verified migration `12`, 15 core/ledger tables (including `593` businesses, `438` invoices, `120` payments, `144` payment allocations, `1905` outbox events, and `3748` audit logs), seeded `free`/`pro`/`premium` plans, invoice/payment/allocation ledger invariants, and inventory reserved-stock invariant in `3s`. (Record real production-sized staging restore timings monthly to confirm `< 1 hour` RTO.)

---

## 10. Application & migration rollback

1. **Application rollback:** Redeploy the previously known good signed `api` and `worker` container image tags (`AIBOS_API_IMAGE` / `AIBOS_WORKER_IMAGE`) and verify `/healthz` and `/readyz`.
2. **Migration safety rule:** Migrations follow expand/contract patterns. **Never** run destructive `down` migrations that drop tables/columns with live production data. For schema bugs after deployment, roll back the application binary (if compatible with expanded schema) or apply a forward-fix migration.

---

## 11. Customer data deletion or export request

> **Product/Legal Gate:** Confirm statutory ledger retention vs erasure rules in [12-open-decisions.md](12-open-decisions.md) before enabling self-service hard deletion.

1. Never hard-delete financial invoices/payments required for tax/audit ledgers.
2. Export tenant-scoped data explicitly scoped by `business_id` after verifying owner identity and written authorization (`customers`, `orders`, `invoices`, `payments`, `audit_logs`).
3. Redact personal contact fields / revoke sessions only per approved legal policy while preserving financial numbering and ledger integrity.
