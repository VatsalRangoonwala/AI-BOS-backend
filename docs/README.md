# AI-BOS Backend Plan

This directory is the engineering plan for turning the AI-BOS frontend from mock data into a production backend.

`AI-BOS.md` remains the product requirements source of truth. These documents turn those requirements into an implementable, testable, and operable backend design. When the product changes, update the relevant decision and contract documents before changing code.

## Status

| Area | Status |
| --- | --- |
| Product scope | Drafted from `AI-BOS.md` |
| Architecture | Implemented |
| Database model | Implemented (Migrations `00001`–`00012`: Foundation, Identity/Tenancy, Customers/Catalog/Inventory, Orders/Idempotency/Outbox, Invoices/Files, Payments/Allocations/Reminders, Analytics/Notifications/Deliveries, AI Assistant, Plans/Subscriptions, and Support/Contact) |
| Backend foundation | Implemented |
| REST contract | OpenAPI 3.1: Health, readiness, auth (with CSRF double-submit & verification resend), `/me` profile, invitations & sessions, businesses, members, customers, catalog, inventory, orders, invoices & presigned PDF URLs, payments & reminders, dashboard/analytics, notifications & preferences, deliveries & outbox replay, AI assistant, plans/subscriptions/webhooks, support tickets & contact APIs |
| Identity & Tenancy | Implemented (Argon2id, rotating refresh tokens, CSRF double-submit cookie protection on cookie mutations, verification/reset email dispatch via Resend/noop async mailer, invitation listing/accept, RBAC, tenant isolation, rate limiting, audit logs) |
| Customers & Catalog | Implemented (CRUD, search, archiving, SKU uniqueness, inventory balances, stock movements, idempotency, live customer ledger) |
| Orders | Implemented (Draft/pending/confirmed/processing/completed/cancelled, atomic stock reservation/deduction/release, `Idempotency-Key`, `If-Match`, audit & outbox events) |
| Invoices & PDFs | Implemented (Draft/sent/partially_paid/paid/overdue/cancelled, sequential numbering on issue, owner-restricted voiding with standalone stock restore, order linking, pure-Go PDF stream, outbox PDF upload to S3-compatible private object storage + SigV4 presigned URLs, share tracking) |
| Payments & Reminders | Implemented (Manual payments, multi-invoice allocations, `Idempotency-Key`, `If-Match`, server-updated invoice/order payment status, live customer ledger, overdue sync, scheduled/immediate payment reminders) |
| Analytics & Notifications | Implemented (Dashboard summary, sales/inventory/customer analytics with Redis versioned caching, low-stock/order/payment/overdue/invite notifications, preferences & WhatsApp opt-in, Resend/WhatsApp Cloud/generic HTTP SMS provider adapters, masked delivery logs, outbox dead-letter visibility & replay) |
| AI assistant | Implemented (Conversations & SSE streaming, dual provider support behind `AI_PROVIDER=gemini|openai` defaulting to Gemini with OpenAI Responses + deterministic local fallback, 7 read tools, 5 write tools with expiring single-use confirmations & version checks, quotas/telemetry/circuit breaker, RBAC & prompt-injection safeguards, evaluation suite) |
| Plans & Razorpay | Implemented (DB-configured `plans`, `subscriptions`, `usage_counters`, `webhook_events`; Razorpay checkout/cancel APIs, raw-body HMAC webhook verification with duplicate & out-of-order protection, worker reconciliation, and live entitlement/quota enforcement across invoices, team seats, WhatsApp, and AI assistant) |
| Support & Contact | Implemented (Workspace support tickets and rate-limited public contact inquiry intake) |
| Operations | Containerized, monitored, and drill-verified (API/worker healthchecks, Prometheus metrics & alerts, production `deploy/` topology, runbooks, release checklist, tested DB backup/restore drill) |

## Reading order

1. [Product scope and acceptance criteria](01-product-and-scope.md)
2. [Architecture and repository design](02-architecture.md)
3. [Domain model and database design](03-domain-and-data-model.md)
4. [REST API contract](04-api-contract.md)
5. [Security and multi-tenancy](05-security-and-multitenancy.md)
6. [AI assistant design](06-ai-assistant.md)
7. [Events and external integrations](07-events-and-integrations.md)
8. [Testing and quality](08-testing-and-quality.md)
9. [Deployment and operations](09-deployment-and-operations.md)
10. [16-week implementation roadmap](10-implementation-roadmap.md)
11. [Frontend mock-data migration](11-frontend-integration.md)
12. [Open product and technical decisions](12-open-decisions.md)
13. [Universal backend task workflow](13-agent-workflow.md)
14. [Operational runbooks](14-operational-runbooks.md)
15. [Production release checklist](15-release-checklist.md)

## Local setup

Prerequisites:

- Go 1.27.4 or a newer compatible Go 1.27 patch release.
- Docker with the Compose plugin.
- Node.js 24 for local OpenAPI linting.

From a clean checkout:

```bash
cp .env.example .env
make docker-up
make migrate-up
curl -i http://localhost:8080/healthz
curl -i http://localhost:8080/readyz
```

`make docker-up` builds and starts separate API and worker containers plus PostgreSQL and Redis. PostgreSQL is the source of truth. Redis is used only for cache and coordination concerns and is never authoritative.

To run the Go processes on the host while dependencies run in Docker:

```bash
docker compose up -d postgres redis
set -a
. ./.env
set +a
go run ./cmd/api
```

Run `go run ./cmd/worker` in a second terminal with the same exported environment. The worker polls `outbox_events` with retries and dead-lettering (including recording generated PDF metadata in `files` on `invoice.issued`) alongside dependency health checks.

## Environment variables

The committed `.env.example` contains local-only values. The application does not load `.env` files itself; export them in the shell or let Docker Compose supply the container environment. Use deployment-managed secrets outside local development.

| Variable | Purpose | Local default |
| --- | --- | --- |
| `APP_ENV` | Required: `local`, `test`, `staging`, or `production` | None |
| `LOG_LEVEL` | Structured JSON log level | `info` |
| `HTTP_ADDR` | API listen address | `:8080` |
| `FRONTEND_ORIGINS` | Comma-separated exact CORS origins | `http://localhost:3000` |
| `HTTP_READ_HEADER_TIMEOUT` | Header read deadline | `5s` |
| `HTTP_READ_TIMEOUT` | Request read deadline | `15s` |
| `HTTP_WRITE_TIMEOUT` | Response write deadline | `20s` |
| `HTTP_IDLE_TIMEOUT` | Keep-alive idle deadline | `60s` |
| `HTTP_REQUEST_TIMEOUT` | Per-request context deadline | `15s` |
| `HTTP_SHUTDOWN_TIMEOUT` | Graceful HTTP drain limit | `15s` |
| `HTTP_MAX_BODY_BYTES` | Maximum request body size | `1048576` |
| `DATABASE_URL` | pgx PostgreSQL connection URL | Local PostgreSQL URL only |
| `DB_POOL_MAX`, `DB_POOL_MIN` | pgx pool bounds | `20`, `2` |
| `DB_CONNECT_TIMEOUT` | PostgreSQL connection deadline | `5s` |
| `DB_HEALTH_TIMEOUT` | PostgreSQL readiness deadline | `2s` |
| `DB_MAX_CONN_LIFETIME` | Maximum pooled connection lifetime | `30m` |
| `DB_MAX_CONN_IDLE_TIME` | Maximum pooled idle time | `5m` |
| `REDIS_URL` | Redis connection URL | `redis://localhost:6379/0` |
| `REDIS_DIAL_TIMEOUT` | Redis connection deadline | `3s` |
| `REDIS_READ_TIMEOUT` | Redis read deadline | `2s` |
| `REDIS_WRITE_TIMEOUT` | Redis write deadline | `2s` |
| `REDIS_HEALTH_TIMEOUT` | Redis readiness deadline | `2s` |
| `JWT_SECRET` | HMAC-SHA256 JWT signing secret (`>= 32` chars required in production) | Local dev key only |
| `ACCESS_TOKEN_TTL`, `REFRESH_TOKEN_TTL` | Access JWT lifetime and rotating refresh cookie session lifetime | `15m`, `168h` |
| `WORKER_HEALTH_INTERVAL` | Worker dependency-check interval | `30s` |
| `WORKER_CLEANUP_INTERVAL`, `WORKER_CLEANUP_BATCH_SIZE` | Scheduled pruning of expired sessions/tokens/idempotency keys/files and stale AI confirmations | `15m`, `500` |
| `METRICS_ENABLED`, `METRICS_TOKEN`, `WORKER_METRICS_ADDR` | Prometheus `/metrics` endpoint toggle, optional bearer auth, and optional worker metrics bind address | `true`, None, None |
| `ANALYTICS_CACHE_TTL` | Redis read-through cache TTL for dashboard/analytics | `15s` |
| `NOTIFICATION_HTTP_TIMEOUT` | HTTP timeout for Resend/WhatsApp API calls | `10s` |
| `EMAIL_PROVIDER` | Email transport mode: `auto`, `resend`, or `smtp` (`smtp` is local/test only) | `auto` |
| `EMAIL_FROM` | Sender address for Resend/SMTP email delivery (production requires verified domain) | `AI-BOS <noreply@aibos.local>` |
| `RESEND_API_KEY`, `RESEND_BASE_URL` | Resend email API key (local uses Mailpit SMTP or noop when unset) and endpoint | None / `https://api.resend.com` |
| `SMTP_ADDR`, `SMTP_USERNAME`, `SMTP_PASSWORD` | Optional local/test SMTP host:port (e.g. `mailpit:1025`, UI `http://localhost:8025`) and auth credentials | None |
| `WHATSAPP_ACCESS_TOKEN`, `WHATSAPP_PHONE_NUMBER_ID`, `WHATSAPP_BASE_URL` | WhatsApp Cloud API credentials and endpoint | None / `https://graph.facebook.com/v21.0` |
| `SMS_ENDPOINT`, `SMS_API_KEY`, `SMS_FROM` | Generic HTTP SMS gateway endpoint, bearer key, and sender ID (local uses noop when `SMS_ENDPOINT` is unset) | None |
| `AI_PROVIDER`, `AI_MODEL` | Active AI provider (`gemini` or `openai`; defaults to `gemini`, or `openai` if only `OPENAI_API_KEY` is set) and optional model override | `gemini` / None |
| `GEMINI_API_KEY`, `GEMINI_BASE_URL`, `GEMINI_MODEL` | Gemini REST API key (`x-goog-api-key`), endpoint, and pinned Gemini model | None / `https://generativelanguage.googleapis.com/v1beta` / `gemini-2.5-flash` |
| `OPENAI_API_KEY`, `OPENAI_BASE_URL`, `OPENAI_MODEL` | OpenAI Responses API key (local uses deterministic tool-calling stub when active provider key is unset), endpoint, and pinned model | None / `https://api.openai.com/v1` / `gpt-4.1-mini` |
| `AI_TIMEOUT`, `AI_STREAM_TIMEOUT`, `AI_MAX_TOOL_LOOPS`, `AI_CONFIRMATION_TTL` | Per-call model timeout, SSE stream budget, loop cap, and confirmation expiry | `20s`, `60s`, `6`, `15m` |
| `AI_MONTHLY_ACTION_LIMIT`, `AI_MONTHLY_COST_CAP_MICROS`, `AI_RATE_LIMIT_PER_MINUTE` | Default monthly assistant action quota, optional cost cap, and per-user burst limit | `25`, `0`, `20` |
| `AI_CIRCUIT_BREAKER_THRESHOLD`, `AI_CIRCUIT_BREAKER_COOLDOWN` | Consecutive provider failure threshold and open-circuit cooldown | `5`, `60s` |
| `RAZORPAY_KEY_ID`, `RAZORPAY_KEY_SECRET`, `RAZORPAY_WEBHOOK_SECRET` | Razorpay API credentials (local uses deterministic stub when key/secret unset) and webhook HMAC secret | None |
| `RAZORPAY_BASE_URL`, `RAZORPAY_HTTP_TIMEOUT`, `SUBSCRIPTION_RECONCILE_INTERVAL` | Razorpay API endpoint, HTTP timeout, and worker subscription reconciliation cadence | `https://api.razorpay.com/v1` / `10s` / `5m` |
| `RAZORPAY_PRO_PLAN_ID`, `RAZORPAY_PREMIUM_PLAN_ID` | Optional Razorpay dashboard plan ID overrides for `pro` and `premium` plans | None |
| `STORAGE_PROVIDER`, `STORAGE_ENDPOINT`, `STORAGE_REGION`, `STORAGE_BUCKET` | Private S3-compatible object storage (Backblaze B2 / Cloudflare R2 / MinIO; `R2_*` aliases also accepted; local uses metadata-only when unset) | `local` / None |
| `STORAGE_ACCESS_KEY`, `STORAGE_SECRET_KEY`, `STORAGE_HTTP_TIMEOUT`, `STORAGE_PRESIGN_TTL` | S3-compatible storage credentials, request timeout, and signed download URL TTL | None / `15s` / `15m` |

`APP_ENV` is always required. `DATABASE_URL`, `REDIS_URL`, and `FRONTEND_ORIGINS` receive defaults only when it is explicitly `local`; they are required in every other environment. Production also requires PostgreSQL TLS, a `rediss://` Redis URL, and HTTPS frontend origins. Wildcard CORS origins are rejected. Connection URLs may contain credentials and must never be printed or committed.

## Development commands

```bash
make fmt              # format Go code
make lint             # go vet and golangci-lint
make test             # unit tests with the race detector
make test-integration # real PostgreSQL and Redis checks; start dependencies first
make build            # build bin/api and bin/worker
make openapi-lint     # validate api/openapi.yaml
make security         # module verification and govulncheck
make load-test        # run k6 1,000-VU API load script (test/load/api_load.js)
make load-test-burst  # run k6 outbox queue-burst script (test/load/outbox_burst.js)
make compose-check    # validate local & deploy/docker-compose.prod.yml configs
make backup-drill     # run timed pg_dump & isolated pg_restore invariant drill
make migrate-up       # apply versioned SQL migrations
make docker-down      # stop local containers
```

The initial migration is a schema-neutral foundation marker. It creates no customer, product, inventory, order, invoice, payment, AI, notification, or subscription table.

## Engineering principles

- PostgreSQL is the source of truth; Redis is a cache, coordination mechanism, and job queue, never the system of record.
- Every tenant-owned row is scoped by `business_id` and every request is authorized against the active membership.
- Financial and stock changes are append-only ledgers with explicit state transitions.
- External side effects run through an outbox and worker with retries and idempotency.
- The AI can propose actions, but application services validate and authorize them. Destructive or financial writes require confirmation.
- The API contract is versioned and generated from OpenAPI; frontend mock types must converge on the same schemas.
- Start as a modular monolith plus worker. Split services only when an observed scaling or ownership boundary justifies it.

## Definition of production ready

The backend is ready for a public MVP when all of the following are true:

- Core user journeys work against real PostgreSQL data with no mock fallbacks.
- Tenant isolation, RBAC, authentication, webhook verification, and audit logging have automated tests.
- Invoice, stock, payment, and subscription operations are idempotent and recoverable.
- Background jobs have retries, dead-letter handling, and visible operational status.
- API p95 is below 300 ms for normal CRUD/dashboard requests under the agreed load profile; AI latency and provider failures are observable.
- Backups have been restored in a drill, deployment rollback is documented, and alerts have an owner.
