# Deployment and operations

## Production topology

- Cloudflare DNS/TLS/WAF in front of the API.
- Two or more stateless Go API replicas behind a load balancer.
- One or more Go worker replicas with queue leases and graceful shutdown.
- Managed PostgreSQL with automated backups and point-in-time recovery.
- Managed Redis with persistence/replication appropriate to its cache/queue role.
- Private Cloudflare R2 bucket for generated files.
- Separate staging and production provider credentials and webhook URLs.

The initial VPS deployment can use Docker Compose with a reverse proxy, but database and Redis should be managed services as soon as the product handles real financial records.

## Deployment manifests and tooling

Reference deployment, edge proxy, monitoring, and backup-drill assets live in the repository:

- Production Compose topology & env template: [deploy/docker-compose.prod.yml](file:///media/drive/Vatsal/personal/AI-BOS-backend/deploy/docker-compose.prod.yml), [deploy/.env.prod.example](file:///media/drive/Vatsal/personal/AI-BOS-backend/deploy/.env.prod.example)
- Reverse proxy & SSE buffering rules: [deploy/Caddyfile](file:///media/drive/Vatsal/personal/AI-BOS-backend/deploy/Caddyfile)
- Prometheus scrape & alert rules: [deploy/monitoring/prometheus.yml](file:///media/drive/Vatsal/personal/AI-BOS-backend/deploy/monitoring/prometheus.yml), [deploy/monitoring/alerts.yml](file:///media/drive/Vatsal/personal/AI-BOS-backend/deploy/monitoring/alerts.yml)
- PostgreSQL backup and ledger-verified restore drill scripts: [scripts/backup-postgres.sh](file:///media/drive/Vatsal/personal/AI-BOS-backend/scripts/backup-postgres.sh), [scripts/restore-verify.sh](file:///media/drive/Vatsal/personal/AI-BOS-backend/scripts/restore-verify.sh)

## Configuration and secrets

Validate configuration at startup (`internal/platform/config`) and fail fast on missing or unsafe values (`JWT_SECRET` >= 32 bytes, PostgreSQL TLS, `rediss://`, exact HTTPS `FRONTEND_ORIGINS` outside `local`/`test`). Keep secrets in the deployment secret manager, not Git or images. Rotate database passwords, Redis credentials, `JWT_SECRET`, `METRICS_TOKEN`, S3/R2 keys, Razorpay secrets, messaging credentials, and AI provider keys using [the credential rotation runbook](14-operational-runbooks.md).

Configuration groups read by `cmd/api` and `cmd/worker`:

```text
APP_ENV, LOG_LEVEL, HTTP_ADDR, FRONTEND_ORIGINS, HTTP_*_TIMEOUT, HTTP_MAX_BODY_BYTES
DATABASE_URL, DB_POOL_MAX, DB_POOL_MIN, DB_*_TIMEOUT, DB_MAX_CONN_*
REDIS_URL, REDIS_*_TIMEOUT
JWT_SECRET, ACCESS_TOKEN_TTL, REFRESH_TOKEN_TTL
STORAGE_PROVIDER, STORAGE_ENDPOINT, STORAGE_REGION, STORAGE_BUCKET, STORAGE_ACCESS_KEY, STORAGE_SECRET_KEY, STORAGE_HTTP_TIMEOUT, STORAGE_PRESIGN_TTL (R2_* aliases also accepted)
AI_PROVIDER, AI_MODEL, GEMINI_API_KEY, GEMINI_BASE_URL, GEMINI_MODEL, OPENAI_API_KEY, OPENAI_BASE_URL, OPENAI_MODEL, AI_TIMEOUT, AI_STREAM_TIMEOUT, AI_MAX_TOOL_LOOPS, AI_CONFIRMATION_TTL, AI_MONTHLY_ACTION_LIMIT, AI_PRO_MONTHLY_ACTION_LIMIT, AI_PREMIUM_MONTHLY_ACTION_LIMIT, AI_MONTHLY_COST_CAP_MICROS, AI_CIRCUIT_BREAKER_*, AI_RATE_LIMIT_PER_MINUTE
RAZORPAY_KEY_ID, RAZORPAY_KEY_SECRET, RAZORPAY_WEBHOOK_SECRET, RAZORPAY_BASE_URL, RAZORPAY_HTTP_TIMEOUT, SUBSCRIPTION_RECONCILE_INTERVAL, RAZORPAY_PRO_PLAN_ID, RAZORPAY_PREMIUM_PLAN_ID
RESEND_API_KEY, RESEND_BASE_URL, EMAIL_FROM, EMAIL_PROVIDER, SMTP_ADDR, SMTP_USERNAME, SMTP_PASSWORD, NOTIFICATION_HTTP_TIMEOUT
WHATSAPP_ACCESS_TOKEN, WHATSAPP_PHONE_NUMBER_ID, WHATSAPP_BASE_URL
SMS_ENDPOINT, SMS_API_KEY, SMS_FROM
ANALYTICS_CACHE_TTL
METRICS_ENABLED, METRICS_TOKEN, WORKER_METRICS_ADDR, WORKER_HEALTH_INTERVAL, WORKER_CLEANUP_INTERVAL, WORKER_CLEANUP_BATCH_SIZE
```

## CI/CD

1. Pull request: format, lint, unit tests, integration containers, migration tests, OpenAPI validation, vulnerability and secret scans, and build.
2. Merge to main: build immutable API/worker images, publish signed artifacts, and deploy to staging.
3. Staging: smoke and contract tests, migration dry run, provider sandbox checks.
4. Production: approval gate, expand/contract migrations, rolling deploy, health checks, smoke test, and monitored rollout.
5. Rollback: redeploy previous image; never roll back a migration that has destroyed data.

## Observability

Every request and job carries a request/trace ID. Emit structured logs for request outcome, actor/business IDs (non-PII), status code, latency, dependency outcome, and error code.

Track dashboards and alerts for:

- API rate, error rate, p50/p95/p99 latency, saturation, and panics.
- Database connections, locks, slow queries, replication/backup status, and storage.
- Redis memory, evictions, latency, and queue age/depth.
- Outbox/job success, retries, dead letters, and oldest pending age.
- PDF, email, WhatsApp, Razorpay, and OpenAI latency/error rates.
- Login failures, suspicious refresh-token reuse, rate-limit blocks, and authorization failures.

Do not put invoice contents, full phone numbers, access tokens, or prompt/customer PII in ordinary logs.

## Reliability targets

- Availability objective: 99.9% for core API endpoints.
- Normal API target: p95 under 300 ms, p99 under 1 second under the agreed load.
- AI target: aim for under five seconds to first useful response, provider-dependent.
- Recovery time objective: within one hour as required by `AI-BOS.md`.
- Set and document an explicit recovery point objective; use point-in-time recovery rather than relying only on daily dumps.

## Backups and disaster recovery

Use automated daily backups plus continuous/WAL point-in-time recovery where available. Encrypt backups and restrict access. Test restoring a staging database from backup at least monthly (`scripts/backup-postgres.sh` and `scripts/restore-verify.sh`), record duration, validate row counts/checksums and invariants for ledgers, and rehearse API/worker/provider recovery. Keep weekly full backups according to the product requirement.

## Runbooks and release checklist

- Detailed incident runbooks (database/Redis outages, stuck dead letters, provider failures, Razorpay backlog, AI circuit spikes, tenant-isolation incidents, secret rotation, PITR restore, rollback, export/deletion): [Operational runbooks](14-operational-runbooks.md)
- Pre-release and rollout verification gates: [Production release checklist](15-release-checklist.md)

