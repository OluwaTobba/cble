# Verification record

Results of commands run during each phase. Each row shows the exact command and its exit code.
A check is "passed" only when the recorded exit code is 0 or the recorded output matches the stated expectation.

## Phase 1 (2026-10-20)

| Item | Command | Result |
|---|---|---|
| Go | `go version` | go1.26.0 windows/amd64 |
| PostgreSQL client | `psql --version` | 17.5 |
| PostgreSQL services | `Get-Service postgresql*` | 17 and 18 running |
| Docker engine | `docker info` | **not running** at the time (superseded by Phase 2 below) |

## Phase 2 (2026-10-21)

### Environment

| Item | Command | Result |
|---|---|---|
| Docker engine | `docker info --format '{{.ServerVersion}}'` | exit 0, `29.2.0` (Docker Desktop). Phase 1 reported the engine stopped; it was running by Phase 2. |
| Go | `go version` | go1.26.9 (pinned in `go.mod` `toolchain` line after the vulnerability review; go1.26.0 was the first toolchain) |
| sqlc | `sqlc version` | v1.31.1 (`go install ...@v1.31.1`) |
| staticcheck | `staticcheck -version` | 2026.2.1 (0.8.1) |
| govulncheck | `govulncheck -version` | v1.8.0 (installed) |
| Base images | `docker pull postgres:17.5`, `docker pull golang:1.26.9` | Both present. `golang:1.26.9` needed two attempts (first attempt broke with `unexpected EOF`). |
| gcr.io reachability | `docker pull gcr.io/distroless/...` | **failed**: `lookup gcr.io: no such host`. Runtime base changed to `scratch`. |

### Code checks (local, Go toolchain)

| Check | Command | Exit | Result |
|---|---|---|---|
| Module tidy | `go mod tidy` | 0 | pins: pgx v5.11.0, goose v3.28.0, client_golang v1.24.1, uuid v1.6.0 |
| Build | `go build ./...` | 0 | |
| Vet | `go vet ./...` | 0 | |
| Unit tests | `go test ./...` | 0 | config, observability, store (guard rules), http (health, readiness, request-ID, metrics labels, graceful drain) |
| Format check | `scripts\fmt-check.ps1` | 0 | after `scripts\fmt.ps1` (exit 0) |
| sqlc reproducible | `scripts\sqlc-check.ps1` | 0 | `sqlc output is reproducible` |
| Static analysis | `staticcheck ./...` | 0 | |

Note: `go test -race` has been accepted by the toolchain but has **not** yet run against a test that
exercises concurrency. Race-detector coverage is a Phase 3 item.

### Docker acceptance (`scripts\acceptance-phase2.ps1`)

Final run on a fresh `ledger-pgdata` volume, with the API and migrate images built from `golang:1.26.9`: **28 checks, 0 failed.** (An earlier run on `golang:1.26` had one checker bug, a membership query that matched built-in `pg_monitor` roles. It was corrected, and the rerun above is the record.)

| Area | Checks that passed |
|---|---|
| Engine and volume | docker engine running; postgres healthy on a fresh volume |
| Role bootstrap (architecture 15.1, 15.2) | role attributes exact match; `ledger_owner > ledger_migrator` membership with inherit=false, set=true, and no other ledger-role memberships; schema `ledger` owned by `ledger_owner`; `ledger_app` cannot create in `public` |
| Migrations (15.3) | `migrate up` on empty database passes ownership audit; goose version table owned by `ledger_owner`; second `up` applies 0; `status` shows 0001 applied; `down` then `up` returns to the same state |
| ledger_app privilege boundary | cannot `SET ROLE ledger_owner`, `SET ROLE ledger_migrator`, `SET SESSION AUTHORIZATION`, `CREATE ROLE`, `CREATE TABLE` in `ledger` or `public` (all `permission denied`) |
| Migrator without SET ROLE | cannot create a table in `ledger` (`permission denied`); with `SET ROLE ledger_owner` creates a table owned by `ledger_owner` |
| Ownership audit | fails with `owned by "ledger_migrator"` when a ledger object has the wrong owner |
| API | `/readyz` 200 and `/healthz` 200 as `ledger_app` |
| Startup guard (15.5) | refuses `ledger_migrator` (member of owner, wrong role); refuses `postgres` (superuser, CREATEROLE, CREATEDB, BYPASSRLS); refuses `ledger_app` that owns an object in `public`; `ledger_owner` cannot log in |
| Log leakage | no password appears in api, migrate, or postgres logs |
| Shutdown | `docker compose stop api` → container exit code 0 |

Readiness during a database outage (run separately):

| Step | Result |
|---|---|
| `/readyz` with database up | 200 |
| `docker compose stop postgres`, then `/readyz` | 503 (`readiness check failed` logged with `context deadline exceeded`) |
| `docker compose start postgres`, then `/readyz` | 200 |

### Security findings

`govulncheck ./...` (v1.8.0) reported **Go standard-library** vulnerabilities in the go1.26.0 toolchain:

| ID | Summary | Fixed in | Reachable in this project |
|---|---|---|---|
| GO-2026-6617 | HTTP/2 server crash via HPACK encoder race in `net/http` | go1.26.9 | Yes (call graph through `http.Serve` and `pgxpool`) |
| GO-2026-6809 | x509 distrusts compromised intermediate certificates | go1.26.10 | Call graph reaches `x509.Certificate.Verify` through `http.Serve`. Only a TLS server or a TLS client verifies a chain. Phase 2 serves plain HTTP and connects to PostgreSQL with `sslmode=disable` in development. |

Action taken: `go.mod` pins `toolchain go1.26.9`, and the Dockerfile builds with `golang:1.26.9`.
After the pin, `govulncheck ./...` on go1.26.9 reports only GO-2026-6809 (exit 3). GO-2026-6617 is cleared.
GO-2026-6809 needs go1.26.10, which was published 2026-10-19. That is inside the two-week
window, so it is **not** pinned yet. It becomes eligible on **2026-11-02**. Until then this finding is an
accepted, time-boxed exception: not reachable through the Phase 2 configuration (no TLS listener,
`sslmode=disable` to PostgreSQL in development). Production TLS configuration is refused by the config package when TLS is disabled, so the exception
must be closed by bumping the toolchain before any TLS deployment.

## Deviations from the plan

1. **Runtime base image.** Plan: distroless. Used `scratch` with UID 65532, because `gcr.io` is not resolvable from this machine. The binaries are static and have no shell.
2. **Build image tag.** `golang:1.26.9`, to match the toolchain pin. The plan said `golang:1.26`.
3. **Module name.** `core-banking-ledger-engine`, without a hosting path.
4. **Local `.env`.** Generated locally with random passwords. It is git-ignored (`git check-ignore` confirms).

## Not yet verified

- `make` targets and `scripts\ci.ps1`: `make` is not installed, and `ci.ps1` has not been run end to end.
- `govulncheck` after the toolchain pin: run on go1.26.9, it reports one finding, GO-2026-6809 (accepted exception below). The `ci` target itself has not been run end to end.
- Phase 3 database invariant tests, race tests against real concurrency, and the `TestMigrationRoundTrip` schema comparison.
- Process-level SIGTERM on Windows. The shutdown path is verified two ways: `docker stop` (exit 0) and the in-flight drain unit test (`TestServeDrainsInFlightRequest`).

## Git

- `git init -b main` ran (exit 0). **No commit yet:** the commit needs the git identity you approved as item 13 ("ask at Phase 2 start"). Commit is pending that identity.
