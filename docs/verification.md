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

## Phase 3 (2026-10-21)

### Commands and results

| Check | Command | Exit | Result |
|---|---|---|---|
| Migrations on fresh volume | `docker compose down -v`; `docker compose run --rm migrate up` | 0 | applied 9 migrations (0001 to 0009); `ownership audit passed` |
| Pure domain tests, race | `go test -race -count=1 ./internal/ledger/` | 0 | pass, including `TestConcurrentReadsAreRaceFree` (goroutines) |
| Database tests | `scripts\test-db.ps1` (runs in `golang:1.26.9` on `ledger_default`) | 0 | 39 tests pass |
| Migration round trip | `DBTEST_ROUNDTRIP=1 scripts\test-db.ps1` | 0 | `TestMigrationRoundTrip` passes: schema fingerprint identical after down to 0 and up |
| Vet, format | `go vet ./...`; `scripts\fmt-check.ps1` | 0, 0 | |
| Unit tests with race | `go test -race ./internal/ledger/ ./internal/config/ ./internal/observability/ ./internal/store/ ./internal/http/` | 0 | all ok |

### Defects found and fixed during the Phase 3 run

1. **Missing `StatementBegin`/`StatementEnd` around function bodies** (migrations 0005 to 0008). Goose split
   the bodies on semicolons. Fixed; the goose documentation requires the markers.
2. **Deferred trigger functions ran as `ledger_app` at COMMIT** and could not call `assert_balanced`
   (`42501`). Fixed by making the two deferred trigger functions `SECURITY DEFINER` (migration 0006).
3. **Duplicate-account check ran only inside `post_journal`**, so a bad request was stored as a rejection.
   Moved to input validation in `submit_money_request` (migration 0008).
4. A test expected a foreign-key error where the guard trigger correctly reports `LG011`. Corrected the test.

Migrations 0005 to 0008 were edited after first application. The local volume was reset and the full
migration set reapplied before the final runs. The reset is local only; nothing was shared.

### Test coverage against the plan's Phase 3 list

Each test named in the plan is implemented, except these, which are out of Phase 3 or renamed:

| Plan name | Implemented as | Note |
|---|---|---|
| `TestFunctionSecurityAttributes` | `TestCatalogFunctionAttributes` | renamed in the plan |
| `TestAppRoleCannotAlterOrCreate` | `TestAppRoleCannotEscalate` | covers the same statements |
| `TestRecordIdempotencyRequiresMarker` | not implemented | `record_idempotency_outcome` was replaced by `submit_money_request` (revision 4, D21). Its guarantees are tested in Phase 4. |
| `TestStatusTransitionParity` | not implemented | Phase 4 (plan) |

### Limits of this evidence

- The database tests share one development database. Immutability forbids cleanup, so rows accumulate across
  runs. Each test uses fresh customers and accounts, so runs do not depend on each other.
- The database tests have **not** yet run under `-race` with concurrent postings. That is Phase 4 work.
- `TestOwnerAppendWithMarkerIsCharacterization` passes by design. It records the owner-level limit.

## Phase 4 (2026-10-22)

### Commands and results

| Check | Command | Exit | Result |
|---|---|---|---|
| sqlc generate | `sqlc generate` | 0 | `ledger.sql.go` generated; nullable arguments use `sqlc.narg` |
| Build and vet | `go build ./...`; `go vet ./...` | 0, 0 | |
| Database, HTTP, and concurrency tests | `scripts\test-db.ps1` | 0 | `internal/store/dbtest` ok; `tests/` ok |
| Same suites under the race detector | `go test -race ./tests/ ./internal/store/dbtest/ ./internal/service/ ./internal/ledger/` in `golang:1.26.9` | 0 | all ok, no data races reported |
| Money paths free of floats | `Select-String` for `float32`/`float64` outside tests and generated code | none found | |

### Layout

- `db/queries/ledger.sql`: sqlc queries. Money writes go only through `submit_money_request`,
  `create_account`, and `change_account_status`.
- `db/sqlc_schema.sql`: schema declaration for sqlc only (goose does not run it).
- `internal/service`: ownership pre-checks, input validation that is not stored, one database call per
  money-moving request, retries on `40P01` and `40001` with the same key, and error mapping.
- `internal/http`: identity middleware (development header), bounded JSON decoding (unknown fields
  refused, decimals refused, 64 KiB limit), replay responses rebuilt from immutable rows.
- `tests/`: HTTP tests (`http_test.go`), direct-call and non-clearing tests (`direct_test.go`), and
  concurrency tests (`concurrency_test.go`).

### Behaviour decisions made in this phase

- **Validation is not stored; business rejections are.** Key syntax, amount range, currency mismatch, self
  transfer, unknown customer, and a missing key are refused before any database call, so a corrected request
  can reuse the key. Frozen or closed accounts, insufficient funds, and balance-limit breaches are stored.
- **Deposit and withdrawal responses** carry `balance_after_minor` for the requesting account. Replays rebuild
  the response from the same immutable rows, so the body matches the original apart from `error.request_id`
  (rule R1).
- **Transient failure test is deterministic.** Another session holds the account's row lock, so the posting
  blocks inside `post_journal`. The request context expires, the statement is cancelled, and nothing is stored.
  After the lock is released, the same key posts once.
- **Unknown or null actor** is refused before storage with `LG015`, because a key row needs a customer.
  The design doc (§8.5) said these were stored; it has been corrected.

### Defects found and fixed in this phase

1. The sqlc schema declaration was missing, so sqlc could not resolve `ledger.*` names. Fixed with
   `db/sqlc_schema.sql`.
2. Nullable function arguments were generated as non-null types (empty strings and zero UUIDs). Fixed with
   `sqlc.narg`, so absent values reach the database as NULL.
3. Concurrency test helper checked only the test accounts' entries, so funding deposits (clearing leg, no
   account) looked unbalanced. Fixed to check every entry of each affected transaction.
4. A test built an idempotency key containing a space, which the syntax rule refuses. Corrected the test key.

### Not covered in Phase 4

- Phase 5 items: reversals of spent funds, statement pagination and snapshots, and reconciliation.
- `TestReversalOverBalanceMaxRejected` is a Phase 5 test (the plan lists it there).
- Race detector runs cover the Phase 4 suites. The API process itself has not been run under load.

## Phase 5 (2026-10-28)

### Commands and results

| Check | Command | Exit | Result |
|---|---|---|---|
| sqlc generate | `sqlc generate` | 0 | `statement.sql.go` generated; window bounds use nullable parameters |
| Build and vet | `go build ./...`; `go vet ./...` | 0, 0 | |
| Unit tests | `go test ./internal/service/ ./internal/config/ ./cmd/reconcile/` | 0 | cursor codec, date and limit rules, reconcile exit codes, reconcile config |
| Database, HTTP, statement, and reconcile suites | `scripts\test-db.ps1` | 0 | `dbtest` ok (one skip: `TestMigrationRoundTrip`, gated by `DBTEST_ROUNDTRIP`); `tests/` ok; `internal/service` ok; `cmd/reconcile` ok |
| Race detector, three runs | `go test -race -count=3 ./tests/ ./internal/service/ ./cmd/reconcile/` in `golang:1.26.9` | 0 | all ok, no `DATA RACE` reported |
| Reconcile as shipped | `docker compose --profile tools run --rm reconcile` | 0 | clean ledger, run as `ledger_readonly` |

### Layout

- `db/queries/statement.sql`: window bounds (§12.3), page reads, involvement check, transaction reads. Reads only.
- `internal/service/statement.go`: statements, history, transaction detail, and the cursor codec. Checks run in
  the order of §12.6, and ownership is checked before any other input.
- `internal/service/service.go`: reversals check involvement before key validation.
- `internal/http/history.go`: routes for statement, transactions, and transaction detail.
- `internal/reconcile/reconcile.go`: checks 1 to 7 of §6.5. Takes a `Querier`, so tests can run it in a transaction.
- `cmd/reconcile`: exit codes 0, 2, and 1. One read-only, repeatable-read transaction per run.
- `compose.yaml` and `Dockerfile`: `reconcile` service and target, under the `tools` profile so `up` does not start it.
- `tests/`: `reversal_test.go`, `statement_test.go`, `access_test.go`, `reconcile_test.go`, and helpers.

### Decisions for your review

These go beyond or interpret the design text. Each needs your approval, or a change to architecture §12 and §6.5.

1. **Cursor carries `as_of`.** §12.6 lists `{v, a, f, t, after, from, to}`. `as_of` is also carried so that
   later pages can repeat the first request's time (§12.4). This is one added field.
2. **Cursor `from` and `to`.** I read step 8 as: a `from` or `to` given on the request must equal the cursor's.
   If the request omits it, the cursor's value is used. A request that supplies a date the cursor lacks is refused.
3. **Transaction detail (§12.5 does not define leg detail).** An involved caller sees each leg's direction and
   amount. For a leg on an account they own, it also shows the account ID and balance after. For other legs it shows
   only `"counterparty": true`. Clearing legs show `"settlement_clearing": true`. The audit summary shows event type
   and time, not the request ID.
4. **Reversal ownership.** Involvement is checked before the key. A caller not involved gets `404` regardless of key syntax.
5. **Chain check.** I implemented §6.5 item 3 literally. A changed `balance_after_minor` is reported at that entry
   and again at the next entry, whose expected value is computed from the changed one.
6. **Reconcile snapshot.** All checks run in one `READ ONLY`, `REPEATABLE READ` transaction, so they see one state.
7. **Test name.** The plan's `TestReversalOverBalanceMaxRejected` is implemented as `TestReverseOverBalanceMaxRefused`,
   the name in the Phase 5 list.

### Limits of this evidence

- **Boundary tests use real posting times.** The plan's example, an entry at `2026-03-10T23:59:59.999999Z`, cannot
  be written without changing triggers for a test. The tests take each posting's real UTC date and check the
  end-of-day and start-of-day rules on it. The exact-microsecond case is not tested end to end. Needs a decision:
  accept this, or allow a test-only way to set `posted_at`.
- **`TestRollbackAfterSequenceAllocation` does not observe the gap.** It proves the rolled-back posting left no
  rows and the balances stayed consistent. It does not assert that `seq` skipped a value.
- **Tamper tests never commit.** Each one runs inside an owner transaction that is rolled back. `DISABLE TRIGGER`
  takes a table lock until rollback, so a concurrent suite that writes to the same table can wait briefly.
- **Checksums are scoped.** The other packages write to the same database concurrently, so each checksum covers only
  the rows its test created. `TestOriginalRowsUnchanged` covers the original transaction's header, entries, and audit
  events.
- **The clean-database reconcile test depends on the shared database.** It passes only while every committed
  posting from every suite is consistent.
- **The API process is not load-tested.** This matches Phase 4.

### Defects found and fixed in this phase

1. sqlc generated `time.Time` for the window bounds, which cannot hold infinity. Changed to nullable parameters
   with `COALESCE` to `-infinity` and `infinity`.
2. `Querier` lacked `QueryRow`, so the reconcile package did not build. Fixed.
3. `go vet` flagged a tautological assertion in the exit-code test. Rewritten.
4. The cursor-tamper test requested a swapped cursor on the other account's route, which is accepted by design.
   The test now asserts the rejection on the original route and the acceptance on the other owned route.
5. The chain-drift test expected `delta = -7`. The code reports `observed - expected`, which is `+7`. The test was corrected.
6. Cursors containing `%` broke URL building in tests. Query values are now escaped.

### Not covered in Phase 5

- Page sizes at exactly 200 items are not tested. The 201 and 0 rejections are.
- No concurrency test for statements against concurrent postings beyond the snapshot and in-flight tests.
- Phase 6 items (metrics wiring, OpenAPI, CI workflow, security review, stress target) are not started.

## Git

- Phase 2 is `b28429e`, Phase 3 is `9d6a1c4`, and Phase 4 is `e3ad665`. All three are on `origin/main`.
- Phase 5 is **not committed**. It needs an explicit instruction.
