# Canonical developer commands. Each target has a PowerShell equivalent in scripts/<target>.ps1.
# fmt rewrites files. fmt-check never writes. CI runs fmt-check, never fmt.
SHELL := /bin/sh
GO    ?= go
BIN   := bin
GEN   := internal/store/db
# Pinned linters. Keep in step with .github/workflows/ci.yml and scripts/openapi-lint.ps1.
REDOCLY_VERSION := 2.71.1
STRESS_DURATION ?= 60s

.DEFAULT_GOAL := help
.PHONY: help build test test-race vet fmt fmt-check lint sqlc sqlc-check openapi-lint stress reconcile smoke \
        migrate-up migrate-down migrate-status up down clean ci

help:
	@echo "targets: build test test-race vet fmt fmt-check lint sqlc sqlc-check openapi-lint stress reconcile smoke migrate-up migrate-down migrate-status up down clean ci"

build:
	$(GO) build -o $(BIN)/api ./cmd/api
	$(GO) build -o $(BIN)/migrate ./cmd/migrate
	$(GO) build -o $(BIN)/reconcile ./cmd/reconcile

test:
	$(GO) test ./...

test-race:
	$(GO) test -race -count=3 -p 1 ./...

vet:
	$(GO) vet ./...

fmt:
	gofmt -w .

fmt-check:
	@unformatted="$$(gofmt -l .)"; \
	if [ -n "$$unformatted" ]; then echo "gofmt: these files need formatting:"; echo "$$unformatted"; exit 1; fi

lint:
	staticcheck ./...
	govulncheck ./...

sqlc:
	sqlc generate

# Regenerates into a temporary copy and compares. This works before the first git commit.
sqlc-check:
	@tmp="$$(mktemp -d)"; cp -r $(GEN) "$$tmp/before"; sqlc generate; \
	if diff -r "$$tmp/before" $(GEN); then echo "sqlc output is reproducible"; else echo "sqlc output changed"; exit 1; fi

openapi-lint:
	npx --yes @redocly/cli@$(REDOCLY_VERSION) lint api/openapi.yaml

# Concurrency suite for a fixed duration. Needs the TEST_* database variables (see tests/helpers_test.go).
# scripts/stress.ps1 sets them for the Compose network.
stress:
	STRESS_DURATION=$(STRESS_DURATION) $(GO) test -race -count=1 -v -run Stress -timeout 30m ./tests/

# Builds every image and runs the stack from an empty volume in a throwaway Compose project. Needs Docker.
# CI runs it as its own job. On Windows, run it from Git Bash: sh scripts/smoke.sh
smoke:
	sh scripts/smoke.sh

# Read-only consistency report. Exit 0 clean, 2 discrepancies, 1 error. Needs DATABASE_READONLY_URL.
reconcile:
	$(GO) run ./cmd/reconcile

migrate-up:
	$(GO) run ./cmd/migrate up

migrate-down:
	$(GO) run ./cmd/migrate down

migrate-status:
	$(GO) run ./cmd/migrate status

up:
	docker compose up -d --build

down:
	docker compose down

clean:
	rm -rf $(BIN) coverage*

ci: fmt-check vet lint test-race sqlc-check openapi-lint
