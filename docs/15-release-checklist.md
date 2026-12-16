# Production release checklist (Week 15 -> Week 16 gate)

Run this checklist before promoting a release to staging or production.

## 1. Automated CI and security gates

- [ ] `make fmt-check` passes with zero unformatted Go files.
- [ ] `make lint` (`go vet` + `golangci-lint`) passes with 0 issues.
- [ ] `make test` (`go test -race ./...`) passes across all packages.
- [ ] `make openapi-lint` passes cleanly on `api/openapi.yaml`.
- [ ] `make test-integration` passes against real PostgreSQL 17 and Redis 8 (including OpenAPI parity, S3 storage, concurrent burst/pool tests, and multi-tenant isolation).
- [ ] `make security` (`go mod verify` + `govulncheck`) reports 0 vulnerabilities affecting code; CI `gitleaks` secret scan passes.
- [ ] `make compose-check` validates `docker-compose.yml` and `deploy/docker-compose.prod.yml`.

## 2. Infrastructure, config, and secrets

- [ ] `APP_ENV=production` configured; `CONFIG` startup validation passes with PostgreSQL TLS (`sslmode=require`/`verify-full`), `rediss://` Redis URL, HTTPS exact `FRONTEND_ORIGINS` (no `*` wildcard), and high-entropy `JWT_SECRET` (`>= 32` chars).
- [ ] `METRICS_TOKEN` configured and `/metrics` blocked on public edge ([Caddyfile](file:///media/drive/Vatsal/personal/AI-BOS-backend/deploy/Caddyfile) returns `404` externally; Prometheus scrapes over internal network).
- [ ] Private R2/S3 bucket configured (`STORAGE_PROVIDER=s3`, no public bucket ACLs); presigned URL download tested.
- [ ] Separate production credentials provisioned for Razorpay (`RAZORPAY_KEY_ID`, `RAZORPAY_KEY_SECRET`, `RAZORPAY_WEBHOOK_SECRET`, `RAZORPAY_PRO_PLAN_ID`, `RAZORPAY_PREMIUM_PLAN_ID`), Resend (`RESEND_API_KEY`, verified `EMAIL_FROM`), WhatsApp Cloud (`WHATSAPP_*`), SMS gateway (`SMS_ENDPOINT`, `SMS_API_KEY`, `SMS_FROM` if SMS is enabled), and Gemini/OpenAI (`GEMINI_API_KEY` / `OPENAI_API_KEY`).
- [ ] Managed PostgreSQL daily backups + continuous WAL PITR enabled; monthly restore drill (`scripts/backup-postgres.sh` + `scripts/restore-verify.sh`) executed and timed within 1-hour RTO.

## 3. Staging load & provider validation

- [ ] Execute `k6` load & burst profiles against staging with realistic data:
  ```bash
  BASE_URL="https://staging-api.example.com" K6_ACCESS_TOKEN="..." make load-test
  BASE_URL="https://staging-api.example.com" K6_ACCESS_TOKEN="..." make load-test-burst
  ```
- [ ] Verify `p95 < 300ms` and `p99 < 1000ms` under 1,000-VU API profile and clean outbox drain under burst load.
- [ ] Verify Razorpay webhook signature verification, subscription checkout activation, and invoice quota enforcement against sandbox/live plan IDs.
- [ ] Confirm alert rules in `deploy/monitoring/alerts.yml` are loaded and wired to on-call notification targets.

## 4. Production deploy sequence (expand / contract)

1. Confirm previous known-good image tags (`AIBOS_API_IMAGE`, `AIBOS_WORKER_IMAGE`) and rollback owner before starting.
2. Run migrations from release artifact / CI runner before rolling application containers:
   ```bash
   DATABASE_URL="$DATABASE_URL" make migrate-up
   ```
3. Perform rolling deploy of `api` and `worker` services (`deploy/docker-compose.prod.yml` or orchestrator).
4. Verify smoke checks on deployed endpoints:
   - `GET /healthz` -> `200` (`{"data":{"status":"ok"}}`)
   - `GET /readyz` -> `200` (both `postgres` and `redis` `ok: true`)
   - Authenticated smoke request with `X-Request-Id` header echoed cleanly
   - Worker `/metrics` reports `aibos_dependency_up{dependency="postgres"} 1` and `aibos_outbox_dead_letter_events 0`
5. Monitor error rate, p95 latency, DB pool saturation, and outbox queue age for the first 24 hours per [14-operational-runbooks.md](14-operational-runbooks.md).
