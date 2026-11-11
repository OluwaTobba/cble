# Equivalent of: make stress. Runs the mixed-workload stress test under the race detector for a fixed duration,
# inside the Compose network (same as scripts\test-db.ps1). Usage: scripts\stress.ps1 [-Duration 60s]
# Requires the stack up and migrated. The final reconciliation covers the whole database, so run it with no other suite.
param([string]$Duration = '60s')
$ErrorActionPreference = 'Stop'
$envMap = @{}
Get-Content .env | ForEach-Object { $k, $v = $_ -split '=', 2; if ($v) { $envMap[$k] = $v } }
$app = "postgres://ledger_app:$($envMap.LEDGER_APP_PASSWORD)@postgres:5432/ledger?sslmode=disable"
$mig = "postgres://ledger_migrator:$($envMap.LEDGER_MIGRATOR_PASSWORD)@postgres:5432/ledger?sslmode=disable"
$ro = "postgres://ledger_readonly:$($envMap.LEDGER_READONLY_PASSWORD)@postgres:5432/ledger?sslmode=disable"
$root = (Get-Location).Path
docker run --rm --network ledger_default `
    -v "${root}:/src" -v ledger-gomod:/go/pkg/mod -w /src `
    -e "TEST_APP_DATABASE_URL=$app" `
    -e "TEST_MIGRATOR_DATABASE_URL=$mig" `
    -e "TEST_READONLY_DATABASE_URL=$ro" `
    -e "STRESS_DURATION=$Duration" `
    golang:1.26.10 go test -race -count=1 -v -run Stress -timeout 30m ./tests/
exit $LASTEXITCODE
