SHELL := /bin/bash
.DEFAULT_GOAL := help

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
DATE    ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS := -s -w \
  -X github.com/shaneburrell/quikticket/internal/version.Version=$(VERSION) \
  -X github.com/shaneburrell/quikticket/internal/version.Commit=$(COMMIT) \
  -X github.com/shaneburrell/quikticket/internal/version.Date=$(DATE)

GO      ?= go
COMPOSE ?= docker compose

.PHONY: help vuln e2e
help: ## Show this help
	@grep -hE '^[a-zA-Z_.-]+:.*?## .*$$' $(MAKEFILE_LIST) \
	  | awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-18s\033[0m %s\n", $$1, $$2}'

## --- go --------------------------------------------------------------------------
.PHONY: build
build: ## Build the server binary into bin/quikticket
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o bin/quikticket ./cmd/quikticket

.PHONY: run
run: build ## Run locally against the compose database
	QUIK_DATABASE_URL=postgres://quikticket:quikticket@localhost:5433/quikticket?sslmode=disable \
	QUIK_HTTP_ADDR=:8090 QUIK_ENV=dev QUIK_LOG_FORMAT=text bin/quikticket serve --seed

.PHONY: test
test: ## Run unit tests
	$(GO) test ./...

.PHONY: test-race
test-race: ## Run tests with the race detector
	$(GO) test -race ./...

# Isolated database per worktree on the shared compose Postgres, so parallel branches
# never migrate, seed or truncate each other's data. The project name is pinned because
# compose derives it from the directory, which differs in every worktree.
DB        ?= qt_test
TEST_DSN  := postgres://quikticket:quikticket@localhost:5433/$(DB)?sslmode=disable
TEST_ENV  := QUIK_DATABASE_URL='$(TEST_DSN)' QUIK_ENV=test QUIK_SESSION_SECRET=test-session-secret-0123456789abcdef
RACE      ?= -race
DBPSQL    := $(COMPOSE) -p quikticket exec -T db psql -U quikticket -d postgres -v ON_ERROR_STOP=1

.PHONY: test-db test-db-reset
test-db: ## DB-backed tests on an isolated database: make test-db DB=qt_<name> [RACE=]
	@[[ "$(DB)" =~ ^qt_[a-z0-9_]+$$ ]] || { echo "DB must match qt_[a-z0-9_]+ (got $(DB))"; exit 1; }
	@$(DBPSQL) -tAc "SELECT 1 FROM pg_database WHERE datname = '$(DB)'" | grep -q 1 \
	  || $(DBPSQL) -c "CREATE DATABASE $(DB) OWNER quikticket"
	CGO_ENABLED=0 $(GO) build -o bin/quikticket ./cmd/quikticket
	$(TEST_ENV) bin/quikticket migrate up
	$(TEST_ENV) bin/quikticket seed
	$(TEST_ENV) $(GO) test $(RACE) -p 1 -count=1 ./...

test-db-reset: ## Drop the isolated test database (DB=qt_<name>) so the next test-db starts clean
	@[[ "$(DB)" =~ ^qt_[a-z0-9_]+$$ ]] || { echo "DB must match qt_[a-z0-9_]+ (got $(DB))"; exit 1; }
	$(DBPSQL) -c "DROP DATABASE IF EXISTS $(DB) WITH (FORCE)"

.PHONY: vet
vet: ## go vet
	$(GO) vet ./...

.PHONY: fmt fmt-check
fmt: ## gofmt + goimports-style local formatting
	$(GO) fmt ./...

fmt-check: ## Check Go formatting without changing files
	test -z "$$($(GO)fmt -l .)"

.PHONY: vuln lint
vuln: ## govulncheck (dependency vulnerabilities, reachable-code aware)
	@if command -v govulncheck >/dev/null; then govulncheck ./...; \
	else echo "govulncheck not installed; using go run (needs network)"; go run golang.org/x/vuln/cmd/govulncheck@latest ./...; fi

lint: ## golangci-lint (when installed)
	@if command -v golangci-lint >/dev/null; then golangci-lint run ./...; else echo "golangci-lint not installed, skipping"; fi

.PHONY: tidy
tidy: ## Tidy and verify modules
	$(GO) mod tidy && $(GO) mod verify

## --- compose ---------------------------------------------------------------------
.PHONY: up
up: ## Start the full stack (db, api, worker, web)
	$(COMPOSE) up --build -d

.PHONY: down
down: ## Stop the stack
	$(COMPOSE) down

.PHONY: clean
clean: ## Stop the stack and delete volumes (destructive)
	$(COMPOSE) down -v --remove-orphans

.PHONY: logs
logs: ## Follow logs from all services
	$(COMPOSE) logs -f --tail=100

.PHONY: tools
tools: ## Also start the debug UI (Adminer on :8081)
	$(COMPOSE) --profile tools up -d dbui

.PHONY: e2e smoke
e2e: ## Playwright journeys against a running compose stack (make up first)
	cd web && npx playwright test

smoke: ## Hit the health, version and stats endpoints
	@echo "healthz:  $$(curl -fsS localhost:8090/healthz)"
	@echo "readyz:   $$(curl -fsS localhost:8090/readyz)"
	@echo "version:  $$(curl -fsS localhost:8090/version)"
	@echo "stats:    $$(curl -fsS localhost:8090/api/v1/stats)"
	@echo "web:      $$(curl -fsS -o /dev/null -w '%{http_code}' localhost:3000/)"

## --- data ------------------------------------------------------------------------
.PHONY: migrate
migrate: ## Apply migrations against the compose database
	QUIK_DATABASE_URL=postgres://quikticket:quikticket@localhost:5433/quikticket?sslmode=disable \
	  $(COMPOSE) run --rm --no-deps api migrate up

.PHONY: seed
seed: ## Seed the demo tenant
	QUIK_DATABASE_URL=postgres://quikticket:quikticket@localhost:5433/quikticket?sslmode=disable \
	  $(COMPOSE) run --rm --no-deps api seed

.PHONY: psql
psql: ## Open psql inside the database container
	$(COMPOSE) exec db psql -U quikticket -d quikticket

## --- web -------------------------------------------------------------------------
.PHONY: web-install
web-install: ## Install frontend dependencies
	cd web && npm install

.PHONY: web-dev
web-dev: ## Vite dev server with API proxy
	cd web && npm run dev

.PHONY: web-check
web-check: ## svelte-check + types
	cd web && npm run check

.PHONY: openapi-gen
openapi-gen: ## Regenerate web/src/lib/api/schema.d.ts from the OpenAPI spec
	npx -y openapi-typescript@7.4.4 internal/openapi/openapi.yaml -o web/src/lib/api/schema.d.ts

.PHONY: openapi-lint
openapi-lint: ## Validate the OpenAPI 3.1 document
	npx -y -p @seriousme/openapi-schema-validator validate-api internal/openapi/openapi.yaml

## --- release ---------------------------------------------------------------------
.PHONY: docker
docker: ## Build both images with release tags
	$(COMPOSE) build --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) --build-arg BUILD_DATE=$(DATE)

INFRA_CHART_DIR ?= ../infra/quikticket/chart
.PHONY: chart-drift
chart-drift: ## Diff charts/quikticket against $(INFRA_CHART_DIR)
	diff -ru -x 'values-*.yaml' charts/quikticket $(INFRA_CHART_DIR)

.PHONY: ci
ci: fmt-check vet lint web-check test-race build ## Everything CI runs, locally
