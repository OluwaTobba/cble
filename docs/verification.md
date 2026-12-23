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

## Phase 6 (2026-11-10)

This phase was interrupted once, by a power and network loss during the first full race run. Recovery found the work
intact and uncommitted. The interrupted run's log had finished and recorded real failures that had not yet been read.
They are listed under "Defects found and fixed".

### Commands and results

| Check | Command | Exit | Result |
|---|---|---|---|
| Toolchain and vulnerabilities | `govulncheck ./...` on go1.26.10 | 0 | No vulnerabilities. Closes the GO-2026-6809 exception from Phase 2. |
| Static checks | `scripts\fmt-check.ps1`, `go vet ./...`, `scripts\lint.ps1` (staticcheck 2026.2.1, govulncheck v1.8.0) | 0, 0, 0 | |
| OpenAPI lint | `npx @redocly/cli@2.71.1 lint api/openapi.yaml` | 0 | valid |
| Local CI | `scripts\ci.ps1` (fmt-check, vet, lint, test-race, sqlc-check, openapi-lint) | 0 | "ci passed". **Database-backed tests skip on the host**, which has no route to the test database. They run in Compose, below. |
| Migration round trip | `DBTEST_ROUNDTRIP=1`, then `scripts\test-db.ps1` | 0 | `TestMigrationRoundTrip` passes: migrations 0001 to 0010 up, down, and up with identical schema fingerprints |
| Full database suite, race, three runs | `scripts\test-db.ps1 -Race -Count 3` | 0 | 678 passes, 0 failures, 0 data races, across `dbtest`, `tests`, `service`, `http`, and `cmd/reconcile`. **This is the second attempt.** The first attempt on the same tree had one failure, `TestTransientFailureStoresNothing` (item 7), which was then fixed. Skipped by design: `TestMigrationRoundTrip` (run separately above) and `TestStressMixedWorkload` (run separately above). |
| Stress, 5 minutes | `scripts\stress.ps1 -Duration 300s` | 0 | 98,672 requests (329 req/s; p50 35 ms, p95 126 ms, p99 249 ms) and 89,318 transactions, all references distinct. Statuses: 201 x 94,472 and 409 x 4,200. 6,969 replays, 0 mismatches. Whole-database reconciliation clean. |

Test packages run with `-p 1`: they share one database (see item 5 below).

### Phase 6 acceptance criteria

| Criterion | Result |
|---|---|
| `make ci` (or `scripts\ci.ps1`) passes locally, exit codes recorded | Met for the host steps. The database-backed tests run separately in Compose (above), because `make` is not installed on this machine and the host cannot reach the test database. |
| `govulncheck ./...` reports no reachable vulnerabilities | Met (exit 0) |
| OpenAPI lint passes, and the route-enumeration test passes | Met. The route test was mutation-checked: removing one operation and one error code from the spec made it fail, and restoring them made it pass. |
| Least-privilege test passes | Met: 61 forbidden statements, plus lock, grant, and positive checks |
| `docs/security-review.md` records a finding and disposition for every item in deliverable 6 | Met |
| The GitHub Actions workflow runs | **Ran once and failed, fix not yet confirmed on GitHub.** The first run failed at `make lint` on a new vulnerability (GO-2026-6859). See "Follow-up after the first GitHub run". |

### Defects found and fixed in this phase

1. **Transaction references could collide (a real defect from Phase 3).** `submit_money_request` built the reference
   from 8 random hex characters, which is 32 bits. By the birthday bound a collision becomes likely near 100,000
   transactions. The stress test reproduced it at about 104,000 rows: `23505` on `journal_transactions_reference_key`,
   returned to an innocent client as `500 INTERNAL`. **Fix:** migration `0010_reference_sequence.sql`. References now
   come from a sequence, so they cannot collide, and they are at least 10 digits after the year, so they cannot equal an
   old 8-character reference. The down migration restores the `0008` body exactly (checked by diff and by the
   round-trip test). Evidence: a 5 minute stress run created 89,318 transactions with 89,318 distinct references.
   **This changes the reference format and adds a migration, which is a design decision. See the report.**
2. **`cmd/reconcile` inherited the API's 5 second statement timeout** and failed with `57014` on a larger database.
   Fixed with `store.ReportingSession()` (4 minutes). Test: `TestReconcileSessionAllowsLongScans`.
3. **A lost database connection returned `500`.** It now maps to `503 UNAVAILABLE`. Test:
   `TestBackendTerminatedMidCallStoresNothing`.
4. **The request timeout only cancelled the context.** It now answers `503` at the deadline. Tests:
   `TestSlowHandlerReturns503` and two others.
5. **Packages shared one database and interfered.** With packages running in parallel, the tamper tests took 15 to 25
   seconds waiting on locks, and one deposit timed out after exactly 10 seconds. With packages run one at a time
   (`-p 1`) the same tests take about 1 second. **The 10 second timeout did not recur, but I did not prove its cause.**
   Lock contention is the likely explanation.
6. **Test bugs.** A terminated-backend test counted rows by a key that repeated across iterations. The stress test
   recorded the wrong owner for reversals (the API correctly answered 404) and replayed requests whose outcome is never
   stored.
7. **`TestTransientFailureStoresNothing` (Phase 4) was not deterministic.** It failed once, on the third of three runs
   under load, with "key stored after a cancelled request". The test released a row lock immediately after the client's
   context expired, while pgx delivers the cancel to the server asynchronously. A statement still waiting could take the
   lock and commit after the client left. That is the case the design answers with 503 and a retry under the same key.
   The test now waits until the server has dropped the waiter. **The race was not reproduced in isolation:** 40 runs
   passed both with and without the wait. The explanation rests on reading the code and on the failure appearing only
   in the full suite. The Phase 4 record's word "deterministic" for this test was too strong.

### Follow-up after the first GitHub run (2026-11-14)

The first push ran the workflow, and it failed at `make lint`. `govulncheck` reported **GO-2026-6859** ("HTTP/1 server
crash due to MaxBytesReader header race in `net/http`"), found in go1.26.10 and fixed in go1.26.11. The finding is
reachable: `decodeJSON` uses `http.MaxBytesReader`, and the API serves HTTP/1. The vulnerability database had updated
after the local `govulncheck` run on 2026-11-10, which was clean at the time. This is the check working as intended.

| Step | Command | Exit | Result |
|---|---|---|---|
| Bump the toolchain | `go.mod` toolchain, `Dockerfile`, `scripts\test-db.ps1`, `scripts\stress.ps1`: go1.26.10 to go1.26.11 | | |
| Vulnerability check | `govulncheck ./...` on go1.26.11 | 0 | No vulnerabilities |
| Local CI | `scripts\ci.ps1` | 0 | "ci passed" |

**Exception to the pinning rule.** go1.26.11 was released on 2026-11-10, so on 2026-11-14 it is 4 days old. The plan
requires pins to be at least two weeks old (eligible 2026-11-24). It is pinned anyway, because the alternative is to
run a toolchain with a known, reachable remote crash in the HTTP server, and a patch release from the Go team is the
case the rule should bend for. This needs your approval, and it can be reverted.

**Verified after Docker was started again (2026-11-14).** The first pull attempt failed on a network drop
("unexpected EOF"); the retry succeeded, and `docker run golang:1.26.11 go version` reports go1.26.11.

| Step | Command | Exit | Result |
|---|---|---|---|
| Image | `docker pull golang:1.26.11` | 0 (second attempt) | go1.26.11 linux/amd64 |
| Images | `docker compose --profile tools build` | 0 | `api`, `migrate`, and `reconcile` build on go1.26.11 |
| Full database suite | `scripts\test-db.ps1 -Race -Count 3` | 0 | 678 passes, 0 failures, 0 data races, first attempt |
| Container smoke test | `docker compose up -d api`, then `/readyz`, `/healthz`, `/metrics` | | 200, 200, 200. The startup privilege guard passed against the real database. |
| Reconcile as shipped | `docker compose --profile tools run --rm reconcile` | 0 | clean |

**GitHub:** the fix was pushed as `5ac072a`, and the user reported the run green.

### Container smoke test in CI (2026-12-03)

The CI workflow ran the Go checks but never built the images or started the stack, so a broken `Dockerfile` or
`compose.yaml` would still have been green. `scripts/smoke.sh` (`make smoke`) now does both, from an empty volume, in
its own Compose project with Docker-assigned ports and random passwords. CI runs it as a second job, and the workflow
also runs weekly, because the vulnerability database changes when the code does not.

| Check | Command | Exit | Result |
|---|---|---|---|
| Smoke test | `sh scripts/smoke.sh` | 0 | images build; empty volume bootstraps; migrations apply from the image; API passes its privilege guard; customer, account, deposit, replayed deposit, balance 5000; reconcile clean |
| Broken configuration | same, with `APP_AUTH_MODE` set to an invalid value | 1 | fails after the readiness wait and prints the API's startup error |
| Development project guard | `SMOKE_PROJECT=ledger sh scripts/smoke.sh` | 1 | refuses, because the script deletes its project's volume |
| Init script as on Linux | `postgres:17.5` with `init-roles.sh` mounted at mode 644 | | the entrypoint sources it; roles bootstrap and initialization completes |
| Vulnerability scan | `govulncheck ./...` | 0 | none found on 2026-12-03 |

The first local run failed because a fixed port was already in use by another project. The script now asks Docker for
free ports.

**Also fixed:** `compose.yaml` published PostgreSQL and the API on all interfaces. Both now bind to `127.0.0.1`.

**Pinning exception closed:** go1.26.11 (released 2026-11-10) is now older than two weeks.

**Not verified at the time:** the new CI job and the schedule had not run on GitHub. (They have since: see the next section.)

### Second CI failure on `main` (2026-12-21)

The `ci` job failed at `make lint`. `govulncheck` reported **GO-2026-7052** (excessive CPU in `net/http`; the trace
goes through `http.statusRecorder.WriteHeader` to the HTTP/2 writer), found in go1.26.11 and fixed in **go1.26.12**.
Every earlier step passed, and the reconcile and round-trip steps were skipped only because the job stopped. As on
2026-11-14, no code had changed: the vulnerability database had. The log came from a downloaded archive, and the
failing step was read directly from it.

go1.26.12 was released on 2026-12-08, so it was 13 days old on 2026-12-21 and reached two weeks on 2026-12-22. It was
pinned one day early, as a second exception to the pinning rule. The exception ends on that date.

| Step | Command | Exit | Result |
|---|---|---|---|
| Bump the toolchain | `go.mod`, `Dockerfile`, `scripts\test-db.ps1`, `scripts\stress.ps1`: go1.26.11 to go1.26.12 | | |
| Vulnerability scan | `govulncheck ./...` on go1.26.12 | 0 | No vulnerabilities |
| Local CI | `scripts\ci.ps1` | 0 | "ci passed" |
| Image | `docker pull golang:1.26.12` | 0 | exists; the registry manifest was also checked first |
| Container smoke test | `sh scripts/smoke.sh` | 0 | passed on go1.26.12 |
| Full database suite, race, three runs | `scripts\test-db.ps1 -Race -Count 3` | 0 | **681 passes, 0 failures, 0 data races** |

#### A real service defect found while verifying

The first full runs on go1.26.12 failed, and the failures turned out to be two different things.

1. **The database was not running.** Docker Desktop had been restarted, and PostgreSQL could not publish host port
   5433, because a Windows PostgreSQL service (`postgresql-x64-17/18`, pid 7500) was listening on `0.0.0.0:5433`.
   Every database test then failed in about 4 seconds on connection. The tests reach PostgreSQL over the Compose network,
   so the host port does not matter to them. The stack was started with `POSTGRES_HOST_PORT=5434` as a shell variable for
   that run. **No file was changed, and `.env` still says 5433.** Anyone who sees `ports are not available` on 5433 has
   the same clash.
2. **A lock timeout returned `500 INTERNAL`.** With the host starved (CPU 100%, about 0.8 GB of 11.8 GB RAM free),
   100 goroutines queued on one account row, waits passed `lock_timeout` (3 s), and PostgreSQL answered `55P03`. The
   service did not recognise that code, so 97 of 100 requests returned `500`. The PostgreSQL log showed 179 lock-timeout
   cancellations. This is ordinary contention, and the statement was aborted, so nothing was stored. It should be a
   `503` that tells the client to retry.
   **Fix:** `55P03` now maps to `503 UNAVAILABLE`, with timeouts and cancelled statements. `CONTENTION` stays reserved
   for exhausted deadlock retries, so a test can still assert that no deadlock reaches a client.
   **Regression test:** `TestLockTimeoutIsUnavailableNotInternal` holds a row lock past `lock_timeout`. **With the
   mapping removed it fails with `500 INTERNAL` after 3.7 s; with it, it passes.**
3. **Three concurrency tests treated any single transient `503` as a failure.** They now retry `503 UNAVAILABLE` with
   the same key, as a real client does (`retryUnavailable`). They still assert exactly 50 successes, no overdraft,
   conservation, and no leaked deadlock (a `CONTENTION` fails them). In the final run no retries were needed.

**Limits.** The first failing run, on a slow host, hit `statement_timeout` (two cancellations, two failures). I could not
reproduce it afterwards: six repeats of that test passed, and I have no run in which the retry path was needed. The
retry change rests on the PostgreSQL log and on reading the code. The host was still at 100% CPU during the final
passing run, so this is evidence of robustness on a slow machine, not of speed.

### Limits of this evidence

- The GitHub Actions workflow failed twice, both times on a new vulnerability report with no code change. Both fixes
  were confirmed green on GitHub.
- `make` is not installed here. `scripts\ci.ps1` runs the same steps. The `Makefile` was edited but never executed.
- The reconciliation mismatch gauge from architecture 14 is not exported (security review, O5).
- Stress covers one API process and one database on one machine. It is not a capacity claim.
- The 5 minute stress run happened before the final change to `TestTransientFailureStoresNothing`, which changed only
  that test. The full suite was rerun after it.

## Phase 7 (2026-12-22)

### Deliverables

`README.md` (the 15 sections from the brief, architecture diagram, decisions linking architecture 16, limitations from
architecture 17.2, the command contract in Makefile and PowerShell forms) and `docs/examples.http` (placeholders only).

### Clean-clone verification

Method: `git clone` of the local repository into an empty directory, with the new `README.md`, `docs/examples.http` and
the `compose.yaml` fix copied over (they were not committed yet). Then the README's steps, in order. Two deviations,
both because this machine already runs a development stack: the Compose project name was `ledger-clean`
(`COMPOSE_PROJECT_NAME`, so the `ledger` project and its volume were never touched) and the host ports in the clone's
`.env` were 5440 and 8090 (the README says to change them if taken).

| Step | Result |
|---|---|
| `.env` created with the README's PowerShell snippet | 4 passwords generated, 24 letters and digits each |
| `docker compose up -d --build`, **first attempt** | **Failed**: `migrate` exited 1, "connection refused" (defect 1 below) |
| `docker compose up -d --build`, after the fix | Exit 0. `migrate` exited 0, `postgres` healthy, `api` up |
| `GET /readyz` | `200 {"status":"ready"}` |
| README curl examples 1 to 8, run with `sh` against the clone | Customer and two accounts created. Deposit `201`. Repeat deposit `201` with `Idempotent-Replayed: true`. Balance 500000. Overdraft `422 INSUFFICIENT_FUNDS`. Transfer posted (status code not captured). Reversal of the earlier deposit `422 INSUFFICIENT_FUNDS` (the balance had fallen below the amount to take back, as architecture 11.2 says). History and statement returned (closing balance 300000). `/metrics` `200` |
| `docker compose --profile tools run --rm reconcile` | Exit 0 |
| Two more cold boots (`down -v`, then `up -d`) | Both: `up` exit 0, `migrate` exited 0, `readyz` 200 |

The clone and its project were removed afterwards (`down -v`). The example requests in `docs/examples.http` were not
run through an HTTP client extension; its requests are the same calls as the curl examples, which were run.

### Commands and results (working tree, after the fix)

| Check | Command | Exit | Result |
|---|---|---|---|
| Format, vet, lint | `scripts\ci.ps1` steps 1 to 3 | 0 | clean; `govulncheck`: No vulnerabilities found |
| Race tests, 3 runs | `scripts\ci.ps1` step 4 (`go test -race -count=3 -p 1 ./...`) | 0 | every package `ok` (database tests skip without the `TEST_*` variables) |
| sqlc reproducibility | `scripts\ci.ps1` step 5 | 0 | "sqlc output is reproducible" |
| OpenAPI lint | `scripts\openapi-lint.ps1` | 0 | "Your API description is valid" |
| Container smoke test | `sh scripts/smoke.sh` | 0 | "smoke: passed" with the new healthcheck |
| Secrets and binaries | `git ls-files` (98 files) matched against `.env`, `*.exe`, `*.pem`, `*.key`, `pgdata`, `*.test`, `bin/`; `git grep` for passwords and private keys | 0 matches | none tracked |

`scripts\ci.ps1` was started three times and **never finished with exit 0 as a single command** in this phase. Every run
had its output redirected. Two runs stopped at `openapi-lint`, where redirecting `npx`'s stderr in Windows PowerShell
5.1 appears to raise a terminating error; the step passes when run directly (exit 0, above). One run ended during
`lint` with no recorded cause; `scripts\lint.ps1` alone then exited 0. The results for steps 1 to 5 come from the log of
the third run.

The full database suite was **not rerun** for Phase 7: the only code-adjacent change is the healthcheck line in
`compose.yaml`, which the smoke test and the three cold boots exercise. The last full run (681 passes, 0 failures, 0
data races) is the one recorded above for go1.26.12.

### Defects found and fixed in this phase

1. **First-boot race.** On an empty volume, the PostgreSQL image starts a temporary server that listens on the Unix
   socket only, runs the init scripts, stops it, and starts the real server. The healthcheck `pg_isready -U postgres -d
   ledger` uses the socket, so it reported healthy during that window. `migrate` (`restart: "no"`) then connected over
   TCP, was refused when the temporary server stopped, and exited 1; `docker compose up` failed. The PostgreSQL log
   shows the temporary server from 04:45:18 to 04:45:20 and TCP listening at 04:45:22. Neither the Go tests nor the
   smoke test or CI had caught it, because it depends on timing (the smoke test passed on go1.26.11 and on this tree
   with the fix). **Fix:** the healthcheck connects over TCP (`pg_isready -h 127.0.0.1 ...`). Evidence it is closed:
   three cold boots and the smoke test passed afterwards. Three passes are not a proof that a race is gone.
2. **README errors found by running it.** Business rejections such as `INSUFFICIENT_FUNDS` return `422`, not `409`;
   the sample error message and the password snippet (which also rewrote a comment line in `.env`) were wrong. Fixed.

### Not verified in Phase 7

- The README on macOS or Linux. The commands were run on Windows, with `sh` from Git Bash and Docker Desktop.
- `make` targets on this machine (`make` is not installed; their PowerShell equivalents ran). CI runs `make ci`.

### GitHub run and follow-up (2026-12-23)

Phase 7 was pushed as `63a4fd6`. Run
[51351594833](https://github.com/OluwaTobba/cble/actions/runs/51351594833), read with `gh run view`: **both jobs
succeeded**. `ci` ran `make ci` as one command on Linux with the database tests enabled, then reconciliation and the
migration round trip. `smoke` ran the stack from an empty volume with the new healthcheck. This meets the plan's
`make ci` criterion, which no single local run of `scripts\ci.ps1` had met.

That run warned that three actions target the deprecated Node.js 20. They now point to releases that declare `node24`
in `action.yml`. The commit SHAs and dates were read from the action repositories with git, and all are over two weeks old:

| Action | From | To | Released |
|---|---|---|---|
| `actions/checkout` | v4.2.2 | v7.0.1 | 2026-07-17 |
| `actions/setup-go` | v5.5.0 | v7.1.0 | 2026-11-16 |
| `actions/setup-node` | v4.4.0 | v7.2.0 | 2026-12-01 |

setup-go now sets `GOTOOLCHAIN=local`. Its source reads the version from the `toolchain` line of `go.mod` first, so it
should install go1.26.12. **The new pins have not run on GitHub yet.** An MIT `LICENSE` was added at the same time.

## Git

- Phase 2 is `b28429e`, Phase 3 is `9d6a1c4`, Phase 4 is `e3ad665`, and Phase 5 is `9aa38f0`. All four are on `origin/main`.
- Phase 6 and its follow-up fixes are on `origin/main` (latest `3667db4`, go1.26.12 and the lock-timeout mapping). Phase 7 is the commit that adds this section.
