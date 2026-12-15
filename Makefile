GO ?= go
BIN_DIR ?= bin
GOOSE_VERSION := v3.27.3
GOOSE_BUILD_TAGS := no_clickhouse no_libsql no_mssql no_mysql no_sqlite3 no_vertica no_ydb
GOLANGCI_LINT_VERSION := v2.15.0
GOVULNCHECK_VERSION := v1.7.0
REDOCLY_VERSION := 2.49.0
DATABASE_URL ?= postgres://aibos:aibos_local@localhost:5432/aibos?sslmode=disable

# for ubuntu system
LOCAL_DATABASE_URL ?= postgres://aibos:aibos_local@localhost:5433/aibos?sslmode=disable

.PHONY: fmt fmt-check lint test test-integration build docker-up docker-up-host docker-up-no-build docker-down migrate-up local-migrate-up openapi-lint security load-test load-test-burst compose-check backup-drill clean

fmt:
	$(GO) fmt ./...

fmt-check:
	@files="$$(gofmt -l $$(find . -type f -name '*.go' -not -path './vendor/*'))"; test -z "$$files" || (echo "$$files" && exit 1)

lint:
	$(GO) vet ./...
	$(GO) run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION) run ./...

test:
	$(GO) test -race ./...

test-integration:
	$(GO) test -race -tags=integration ./test/integration

build:
	mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 $(GO) build -trimpath -o $(BIN_DIR)/api ./cmd/api
	CGO_ENABLED=0 $(GO) build -trimpath -o $(BIN_DIR)/worker ./cmd/worker

docker-up:
	docker compose up -d --build

# for ubuntu hosts where Docker bridge egress is restricted
docker-up-host:
	docker build --network host --build-arg TARGET=api -t ai-bos-api .
	docker build --network host --build-arg TARGET=worker -t ai-bos-worker .
	docker compose -f docker-compose.yml -f docker-compose.host.yml up -d --no-build

docker-up-no-build:
	docker compose up -d --no-build

docker-down:
	docker compose down

migrate-up:
	$(GO) run -tags="$(GOOSE_BUILD_TAGS)" github.com/pressly/goose/v3/cmd/goose@$(GOOSE_VERSION) -dir migrations postgres "$(DATABASE_URL)" up

# for ubuntu system
local-migrate-up:
	$(GO) run -tags="$(GOOSE_BUILD_TAGS)" github.com/pressly/goose/v3/cmd/goose@$(GOOSE_VERSION) -dir migrations postgres "$(LOCAL_DATABASE_URL)" up

openapi-lint:
	npx --yes @redocly/cli@$(REDOCLY_VERSION) lint api/openapi.yaml

security:
	$(GO) mod verify
	$(GO) run golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION) ./...

load-test:
	k6 run test/load/api_load.js

load-test-burst:
	k6 run test/load/outbox_burst.js

compose-check:
	docker compose -f docker-compose.yml config -q
	PROXY_SITE_ADDRESS=api.example.com FRONTEND_ORIGINS=https://app.example.com DATABASE_URL="postgres://u:p@db:5432/aibos?sslmode=require" REDIS_URL="rediss://:p@redis:6379/0" JWT_SECRET=aibos-local-development-secret-key-32b-min EMAIL_FROM="AI-BOS <noreply@example.com>" METRICS_TOKEN=metrics-token docker compose -f deploy/docker-compose.prod.yml config -q

backup-drill:
	@drill_dir="$${TMPDIR:-/tmp}/aibos-backup-drill-$$$$"; \
	mkdir -p "$$drill_dir"; \
	trap 'rm -rf "'"$$drill_dir"'"' EXIT; \
	./scripts/backup-postgres.sh --docker postgres "$$drill_dir/aibos.dump" && \
	./scripts/restore-verify.sh --docker postgres "$$drill_dir/aibos.dump"

clean:
	rm -f $(BIN_DIR)/api $(BIN_DIR)/worker
