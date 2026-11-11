# Runs the database tests (internal/store/dbtest) and the HTTP, concurrency, statement, reconciliation, and
# hardening tests (tests/) inside the Compose network, so they reach PostgreSQL as "postgres" with the same roles the
# API and the reconcile command use. Requires: stack up and migrated (docker compose up -d postgres;
# docker compose run --rm migrate up). Set DBTEST_ROUNDTRIP=1 to include the destructive round-trip test.
# -Race adds the race detector. -Count repeats each test (the plan's acceptance run is -Race -Count 3).
param([switch]$Race, [int]$Count = 1)
$ErrorActionPreference = 'Stop'
$envMap = @{}
Get-Content .env | ForEach-Object { $k, $v = $_ -split '=', 2; if ($v) { $envMap[$k] = $v } }
$app = "postgres://ledger_app:$($envMap.LEDGER_APP_PASSWORD)@postgres:5432/ledger?sslmode=disable"
$mig = "postgres://ledger_migrator:$($envMap.LEDGER_MIGRATOR_PASSWORD)@postgres:5432/ledger?sslmode=disable"
$ro = "postgres://ledger_readonly:$($envMap.LEDGER_READONLY_PASSWORD)@postgres:5432/ledger?sslmode=disable"
$su = "postgres://postgres:$($envMap.POSTGRES_SUPERUSER_PASSWORD)@postgres:5432/ledger?sslmode=disable"
$root = (Get-Location).Path
$roundtrip = if ($env:DBTEST_ROUNDTRIP) { $env:DBTEST_ROUNDTRIP } else { '' }
$flags = @("-count=$Count", '-v')
if ($Race) { $flags = @('-race') + $flags }
docker run --rm --network ledger_default `
    -v "${root}:/src" -v ledger-gomod:/go/pkg/mod -w /src `
    -e "TEST_APP_DATABASE_URL=$app" `
    -e "TEST_MIGRATOR_DATABASE_URL=$mig" `
    -e "TEST_READONLY_DATABASE_URL=$ro" `
    -e "TEST_SUPERUSER_DATABASE_URL=$su" `
    -e "DBTEST_ROUNDTRIP=$roundtrip" `
    golang:1.26.10 go test @flags -p 1 ./internal/store/dbtest/ ./tests/ ./internal/service/ ./internal/http/ ./cmd/reconcile/
exit $LASTEXITCODE
