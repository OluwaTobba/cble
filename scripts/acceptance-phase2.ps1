# Phase 2 acceptance checks against the Docker Compose stack. Each check prints PASS or FAIL.
# Exits 1 if any check fails. Destroys the local ledger-pgdata volume first, so bootstrap runs on a fresh volume.
# Run from the project root: powershell -NoProfile -ExecutionPolicy Bypass -File scripts\acceptance-phase2.ps1
$ErrorActionPreference = 'Continue'
$script:results = @()

function Check([string]$Name, [bool]$Ok, [string]$Detail = '') {
    $tag = if ($Ok) { 'PASS' } else { 'FAIL' }
    $script:results += [pscustomobject]@{ Check = $Name; Result = $tag; Detail = $Detail }
    Write-Output ("{0} {1} {2}" -f $tag, $Name, $(if ($Detail) { "| $Detail" } else { '' }))
}

# Run psql inside the postgres container, as the given role, over the local socket.
function Sql([string]$User, [string]$Sql, [string]$Db = 'ledger') {
    $out = docker compose exec -T postgres psql -U $User -d $Db -X -A -t -v ON_ERROR_STOP=1 -c $Sql 2>&1
    [pscustomobject]@{ Code = $LASTEXITCODE; Out = (($out | Out-String).Trim()) }
}

function EnvValue([string]$Key) {
    $line = Get-Content .env | Where-Object { $_ -match "^$Key=" } | Select-Object -First 1
    if (-not $line) { throw "$Key missing from .env" }
    return $line.Substring($Key.Length + 1)
}

# 1. Docker engine
$info = docker info --format '{{.ServerVersion}}' 2>&1
Check 'docker engine running' ($LASTEXITCODE -eq 0) "server=$info"
if ($LASTEXITCODE -ne 0) { exit 1 }

# 2. Fresh volume and healthy postgres
docker compose down -v --remove-orphans | Out-Null
docker compose up -d postgres | Out-Null
$healthy = $false
for ($i = 0; $i -lt 60 -and -not $healthy; $i++) {
    $status = docker inspect --format '{{.State.Health.Status}}' ledger-postgres-1 2>$null
    if ($status -eq 'healthy') { $healthy = $true } else { Start-Sleep -Seconds 2 }
}
Check 'postgres healthy on fresh volume' $healthy

$pgPass = EnvValue 'LEDGER_APP_PASSWORD'
$migPass = EnvValue 'LEDGER_MIGRATOR_PASSWORD'

# 3. Role bootstrap (architecture 15.1, 15.2)
$r = Sql 'postgres' "SELECT string_agg(rolname||':'||rolsuper||':'||rolcreaterole||':'||rolcreatedb||':'||rolbypassrls||':'||rolcanlogin, ',' ORDER BY rolname) FROM pg_roles WHERE rolname LIKE 'ledger_%'"
$want = 'ledger_app:false:false:false:false:true,ledger_migrator:false:false:false:false:true,ledger_owner:false:false:false:false:false,ledger_readonly:false:false:false:false:true'
Check 'role attributes match 15.1' ($r.Out -eq $want) $r.Out

$r = Sql 'postgres' "SELECT string_agg(r.rolname||'>'||m.rolname||':inherit='||am.inherit_option||':set='||am.set_option, ',') FROM pg_auth_members am JOIN pg_roles r ON r.oid=am.roleid JOIN pg_roles m ON m.oid=am.member WHERE r.rolname LIKE 'ledger_%' OR m.rolname LIKE 'ledger_%'"
Check 'only ledger_migrator is member of ledger_owner (no inherit, set allowed)' ($r.Out -eq 'ledger_owner>ledger_migrator:inherit=false:set=true') $r.Out

$r = Sql 'postgres' "SELECT pg_get_userbyid(nspowner) FROM pg_namespace WHERE nspname='ledger'"
Check 'schema ledger owned by ledger_owner' ($r.Out -eq 'ledger_owner') $r.Out

$r = Sql 'postgres' "SELECT has_schema_privilege('ledger_app','public','CREATE')"
Check 'ledger_app cannot CREATE in public' ($r.Out -eq 'f') $r.Out

# 4. Migrations as ledger_migrator with SET ROLE ledger_owner
$up = docker compose run --rm migrate up 2>&1 | Out-String
Check 'migrate up on empty database passes audit' ($LASTEXITCODE -eq 0 -and $up -match 'ownership audit passed') ($up.Trim() -replace "`r?`n", ' / ')

$r = Sql 'postgres' "SELECT pg_get_userbyid(relowner) FROM pg_class WHERE relname='goose_db_version' AND relnamespace=to_regnamespace('ledger')"
Check 'goose version table owned by ledger_owner (15.3 verification item)' ($r.Out -eq 'ledger_owner') $r.Out

$again = docker compose run --rm migrate up 2>&1 | Out-String
Check 'second migrate up is a no-op' ($LASTEXITCODE -eq 0 -and $again -match 'applied 0 migration') ($again.Trim() -replace "`r?`n", ' / ')

$status = docker compose run --rm migrate status 2>&1 | Out-String
Check 'migrate status shows 0001 applied' ($status -match 'applied .*0001_init.sql') ($status.Trim() -replace "`r?`n", ' / ')

$down = docker compose run --rm migrate down 2>&1 | Out-String
$up2 = docker compose run --rm migrate up 2>&1 | Out-String
Check 'migrate down then up returns to the same state' ($LASTEXITCODE -eq 0 -and $up2 -match 'applied 1 migration') ($up2.Trim() -replace "`r?`n", ' / ')

# 5. Privilege boundaries of ledger_app (each must fail)
$escalations = @(
    @{ Name = 'ledger_app cannot SET ROLE ledger_owner';         Sql = 'SET ROLE ledger_owner' },
    @{ Name = 'ledger_app cannot SET ROLE ledger_migrator';      Sql = 'SET ROLE ledger_migrator' },
    @{ Name = 'ledger_app cannot SET SESSION AUTHORIZATION';     Sql = 'SET SESSION AUTHORIZATION postgres' },
    @{ Name = 'ledger_app cannot CREATE ROLE';                   Sql = 'CREATE ROLE probe_role' },
    @{ Name = 'ledger_app cannot CREATE TABLE in ledger';        Sql = 'CREATE TABLE ledger.probe (id int)' },
    @{ Name = 'ledger_app cannot CREATE TABLE in public';        Sql = 'CREATE TABLE public.probe (id int)' }
)
foreach ($e in $escalations) {
    $r = Sql 'ledger_app' $e.Sql
    Check $e.Name ($r.Code -ne 0 -and $r.Out -match 'permission denied') $r.Out
}

# 6. Migrator without SET ROLE cannot write DDL; with SET ROLE it creates owner-owned objects
$r = Sql 'ledger_migrator' 'CREATE TABLE ledger.probe (id int)'
Check 'migrator without SET ROLE cannot CREATE TABLE in ledger' ($r.Code -ne 0 -and $r.Out -match 'permission denied') $r.Out

$r = Sql 'ledger_migrator' "SET ROLE ledger_owner; CREATE TABLE ledger.probe (id int); SELECT pg_get_userbyid(relowner) FROM pg_class WHERE relname='probe' AND relnamespace=to_regnamespace('ledger')"
Check 'migrator with SET ROLE creates ledger_owner-owned table' ($r.Code -eq 0 -and $r.Out -match 'ledger_owner$') $r.Out
Sql 'postgres' 'DROP TABLE ledger.probe' | Out-Null

# 7. Ownership audit must fail on a mismatched owner
Sql 'postgres' 'CREATE TABLE ledger.audit_probe (id int)' | Out-Null
Sql 'postgres' 'ALTER TABLE ledger.audit_probe OWNER TO ledger_migrator' | Out-Null
$audit = docker compose run --rm migrate status 2>&1 | Out-String
Check 'ownership audit fails when an object is owned by the migrator' ($LASTEXITCODE -ne 0 -and $audit -match 'owned by') ($audit.Trim() -replace "`r?`n", ' / ')
Sql 'postgres' 'DROP TABLE ledger.audit_probe' | Out-Null

# 8. API starts as ledger_app, passes the privilege guard, and serves health and readiness
docker compose up -d api | Out-Null
$ready = $false
for ($i = 0; $i -lt 30 -and -not $ready; $i++) {
    try { $resp = Invoke-WebRequest -UseBasicParsing -Uri 'http://localhost:8080/readyz'; if ($resp.StatusCode -eq 200) { $ready = $true } } catch { Start-Sleep -Seconds 1 }
}
Check 'api readyz returns 200 as ledger_app' $ready
try { $h = Invoke-WebRequest -UseBasicParsing -Uri 'http://localhost:8080/healthz'; Check 'api healthz returns 200' ($h.StatusCode -eq 200) "status=$($h.StatusCode)" } catch { Check 'api healthz returns 200' $false $_.Exception.Message }

# 9. Startup guard refuses unsafe identities (api started as a one-off container with a different DSN)
function GuardRun([string]$User, [string]$Password) {
    $dsn = "postgres://${User}:${Password}@postgres:5432/ledger?sslmode=disable"
    $out = docker compose run --rm -e "DATABASE_URL=$dsn" api 2>&1 | Out-String
    [pscustomobject]@{ Code = $LASTEXITCODE; Out = $out }
}
$g = GuardRun 'ledger_migrator' $migPass
Check 'guard refuses ledger_migrator as application role' ($g.Code -ne 0 -and $g.Out -match 'privilege guard refused') ($g.Out.Trim() -replace "`r?`n", ' / ')

$g = GuardRun 'postgres' (EnvValue 'POSTGRES_SUPERUSER_PASSWORD')
Check 'guard refuses postgres superuser' ($g.Code -ne 0 -and $g.Out -match 'superuser') ($g.Out.Trim() -replace "`r?`n", ' / ')

Sql 'postgres' 'CREATE TABLE public.guard_probe (id int)' | Out-Null
Sql 'postgres' 'ALTER TABLE public.guard_probe OWNER TO ledger_app' | Out-Null
$g = GuardRun 'ledger_app' $pgPass
Check 'guard refuses ledger_app owning an object in public' ($g.Code -ne 0 -and $g.Out -match 'owns an object') ($g.Out.Trim() -replace "`r?`n", ' / ')
Sql 'postgres' 'DROP TABLE public.guard_probe' | Out-Null

$g = GuardRun 'ledger_owner' $pgPass
Check 'ledger_owner login refused (rolcanlogin is false, checked in section 3)' ($g.Code -ne 0 -and $g.Out -match 'not permitted to log in|password authentication failed') ($g.Out.Trim() -replace "`r?`n", ' / ')

# 10. Logs never contain a DSN or a password
$logs = docker compose logs --no-color api migrate postgres 2>&1 | Out-String
$leak = @($pgPass, $migPass, (EnvValue 'POSTGRES_SUPERUSER_PASSWORD'), (EnvValue 'LEDGER_READONLY_PASSWORD')) | Where-Object { $logs.Contains($_) }
Check 'no password appears in container logs' ($leak.Count -eq 0 -and -not ($logs -match 'postgres://')) "matches=$($leak.Count)"

# 11. SIGTERM through Docker: the container stops with exit code 0 after draining
docker compose stop -t 20 api | Out-Null
$exit = docker inspect --format '{{.State.ExitCode}}' ledger-api-1 2>$null
Check 'api exits 0 on SIGTERM via docker stop' ($exit -eq '0') "exit=$exit"

Write-Output ''
$failed = @($script:results | Where-Object { $_.Result -eq 'FAIL' })
Write-Output ("{0} checks, {1} failed" -f $script:results.Count, $failed.Count)
if ($failed.Count -gt 0) { exit 1 }
exit 0
