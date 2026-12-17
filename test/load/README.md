# Load and Queue-Burst Testing (`k6`)

These scripts validate the performance targets in `docs/08-testing-and-quality.md`:
- Normal API CRUD/dashboard reads: `p95 < 300ms` and `p99 < 1000ms` up to 1,000 concurrent virtual users (`MAX_VUS=1000`).
- Outbox queue burst handling: worker drains concurrent `order.confirmed` / notification bursts without starving API DB connections.

## Prerequisites

- Running API + Worker + PostgreSQL + Redis (`make docker-up` or staging target).
- Either local [`k6`](https://k6.io/docs/get-started/installation/) or Docker (`grafana/k6`).

## Run 1,000-VU API Load Test

```bash
# Against local or staging API
k6 run -e BASE_URL=http://localhost:8080 -e MAX_VUS=1000 test/load/api_load.js

# Or via Docker
docker run --rm --network host -i grafana/k6 run \
  -e BASE_URL=http://localhost:8080 -e MAX_VUS=1000 - < test/load/api_load.js
```

### Optional Environment Variables

| Variable | Default | Purpose |
| --- | --- | --- |
| `BASE_URL` | `http://localhost:8080` | Target API base URL |
| `MAILPIT_URL` | `http://localhost:8025` | Local Mailpit HTTP API URL used by setup to read verification tokens when registering a fresh user |
| `LOGIN_EMAIL` / `LOGIN_PASSWORD` | _unset_ | Pre-verified user credentials for `POST /api/v1/auth/login` when testing without Mailpit (e.g., staging) |
| `AUTH_TOKEN` | _unset_ | Pre-issued access token (skip register/verify/login during setup) |
| `MAX_VUS` | `1000` | Peak concurrent virtual users |
| `RAMP_UP` / `HOLD_DURATION` / `RAMP_DOWN` | `30s` / `1m` / `15s` | Stage durations |
| `CREATE_INVOICES` | `false` | Set `true` when using a Pro/Premium workspace (`AUTH_TOKEN`, `BUSINESS_ID`, `CUSTOMER_ID`, `PRODUCT_ID`) to avoid the Free plan's 25-invoice limit |

## Run Outbox Queue-Burst Test

```bash
k6 run -e BASE_URL=http://localhost:8080 -e BURST_VUS=50 -e BURST_DURATION=30s test/load/outbox_burst.js
```

After the burst, inspect `/metrics` for `aibos_outbox_pending_events`, `aibos_outbox_dead_letter_events`, `aibos_db_pool_acquired_conns`, and `aibos_http_request_duration_seconds`.
