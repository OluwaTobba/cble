# Canonical developer commands. Each target has a PowerShell equivalent in scripts/<target>.ps1.
# fmt rewrites files. fmt-check never writes. CI runs fmt-check, never fmt.
SHELL := /bin/sh
GO    ?= go
BIN   := bin
GEN   := internal/store/db

.DEFAULT_GOAL := help
.PHONY: help build test test-race vet fmt fmt-check lint sqlc sqlc-check \
        migrate-up migrate-down migrate-status up down clean ci

help:
	@echo "targets: build test test-race vet fmt fmt-check lint sqlc sqlc-check migrate-up migrate-down migrate-status up down clean ci"

build:
	$(GO) build -o $(BIN)/api ./cmd/api
	$(GO) build -o $(BIN)/migrate ./cmd/migrate

test:
	$(GO) test ./...

test-race:
	$(GO) test -race -count=3 ./...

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

ci: fmt-check vet lint test-race sqlc-check
