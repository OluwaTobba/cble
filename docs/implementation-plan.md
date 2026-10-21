# Implementation Plan

Companion to [architecture.md](architecture.md) (design revision 4). Each phase lists deliverables and
acceptance criteria. A phase is complete only when every criterion is verified by a command whose
output is recorded, not by reading the code.

**Status:** no phase has started. Phase 2 is on hold until **every** item in
[architecture.md §17.1](architecture.md#171-decisions-requiring-approval) has an explicit response.
Silence is not approval. Nothing in revision 4
is implemented or verified.

---

## Environment baseline

Each row states when the result was obtained. Nothing here is rechecked silently.

| Item | Result | Obtained | Status |
|---|---|---|---|
| Go toolchain | `go1.26.0 windows/amd64` | Phase 1, 2026-10-20 | Found |
| PostgreSQL client | `psql 17.5` | Phase 1, 2026-10-20 | Found |
| PostgreSQL server | Windows services `postgresql-x64-17` and `postgresql-x64-18`: **Running** | Phase 1, 2026-10-20 | Not rechecked |
| Docker CLI and Compose | Client `29.2.0`, Compose `v5.0.2` | Phase 1, 2026-10-20 | Found |
| Docker engine | At Phase 1 the engine pipe was missing, so the engine was **not running**. The current state was not checked in revision 4. | Phase 1, 2026-10-20 | **Must be checked at Phase 2 start** |
| Git | Installed. The project directory is **not** a repository. | Phase 1, 2026-10-20 | Found |
| sqlc | Not installed | Phase 1, 2026-10-20 | Install as a pinned Go tool in Phase 2 |
| goose CLI | Not installed. **Not needed**: migrations use the goose library (see below). | Phase 1, 2026-10-20 | Not required |
| make | Not installed | Phase 1, 2026-10-20 | Optional; PowerShell scripts cover Windows |
| Module proxy | `proxy.golang.org` returned HTTP 200 for the sqlc module list | Phase 1, 2026-10-20 | Reachable |
| C compiler (for `-race`) | MinGW-w64 `gcc` 16.2.0 on `PATH`; `go env CGO_ENABLED` = `1` | Revision 4, 2026-10-21 | Found |
| `go test -race` | Exit 0 in a scratch module with **no test files** | Revision 4, 2026-10-21 | Accepted by toolchain. **Not a race test.** |
| PowerShell `fmt-check` and `fmt` | See the command contract below | Revision 4, 2026-10-21 | Tested in scratch module |

**Scratch test (revision 4).** In a scratch Go module outside the project, with one unformatted file:

| Step | Command | Exit code |
|---|---|---|
| Check unformatted | `powershell -NoProfile -ExecutionPolicy Bypass -File scripts\fmt-check.ps1` | `1` (printed the file name) |
| Rewrite | `scripts\fmt.ps1` (runs `gofmt -w .`) | `0` |
| Check after rewrite | `scripts\fmt-check.ps1` | `0` |
| Vet | `go vet ./...` | `0` |

The scripts were run in a child process, so `exit` does not end the interactive shell.

The project directory is empty, so no existing files need preserving.

---

## Toolchain and dependencies

| Concern | Choice | Notes |
|---|---|---|
| Language | Go 1.26 | `go.mod` declares the minimum after Phase 2 verification |
| PostgreSQL driver | `github.com/jackc/pgx/v5` | Pool, SQLSTATE via `pgconn.PgError`, `AfterConnect` hook for session settings and `SET ROLE` |
| SQL codegen | `sqlc` (pinned via `go install ...@vX.Y.Z`), `sql_package: pgx/v5` | Generated code is committed. Compatibility with PL/pgSQL bodies is unverified (architecture §17.2, item 12). |
| Migrations | **`github.com/pressly/goose/v3` library**, pinned in `go.mod`, called from `cmd/migrate` | Not the goose CLI. No CLI binary is needed in Compose, CI, or the Makefile. golang-migrate is the alternative (architecture §17.1, item 6). |
| UUIDs | `github.com/google/uuid` | sqlc override target |
| Logging | `log/slog` | Standard library |
| Metrics | `github.com/prometheus/client_golang` | Standard exporter |
| HTTP | `net/http` `ServeMux` with Go 1.22+ patterns | No router dependency |
| Tests | `testing`, real PostgreSQL, `-race` | No mock database |
| Static analysis | `go vet`; `staticcheck` and `govulncheck` (both pinned) | `golangci-lint` deferred |

Version pins are verified in Phase 2. Each must be at least two weeks old when pinned.

---

## Command contract

Makefile targets are the canonical names. Each has a PowerShell equivalent in `scripts\<target>.ps1`,
run as `powershell -NoProfile -ExecutionPolicy Bypass -File scripts\<target>.ps1`. Every script sets
`$ErrorActionPreference = 'Stop'` and ends with `exit $LASTEXITCODE`.

| Target | Meaning | Makefile recipe | PowerShell equivalent | Test status |
|---|---|---|---|---|
| `fmt` | **Rewrites** files | `gofmt -w .` | `scripts\fmt.ps1` | **Tested** (exit 0) |
| `fmt-check` | **Never writes.** Fails if any file is unformatted. CI uses this. | `test -z "$$(gofmt -l .)"` | `scripts\fmt-check.ps1` (fails with `exit 1` and lists files) | **Tested** (exit 1 on unformatted, 0 on clean) |
| `vet` | Static checks | `go vet ./...` | `go vet ./...` | Tested on scratch module (exit 0) |
| `lint` | staticcheck and govulncheck | `staticcheck ./... && govulncheck ./...` | `scripts\lint.ps1` | Not tested |
| `test` | Unit and integration tests | `go test ./...` | `go test ./...` | Not tested |
| `test-race` | Race detector, repeated | `go test -race -count=3 ./...` | Same command | Accepted on scratch module. **No race test exists yet.** |
| `sqlc` | Generate code | `sqlc generate` | `sqlc generate` | Not tested (sqlc not installed) |
| `sqlc-check` | Generation is reproducible | `sqlc generate && git diff --exit-code -- internal/store/db` | `scripts\sqlc-check.ps1` | Not tested |
| `migrate-up` | Apply migrations as migrator | `go run ./cmd/migrate up` | Same command | Not tested |
| `migrate-down` | Roll back one migration | `go run ./cmd/migrate down` | Same command | Not tested |
| `migrate-status` | Show migration state | `go run ./cmd/migrate status` | Same command | Not tested |
| `up` / `down` | Start or stop Compose | `docker compose up -d` / `docker compose down` | Same commands | Not tested (Docker engine status unconfirmed) |
| `reconcile` | Read-only report | `go run ./cmd/reconcile` | Same command | Not tested |
| `stress` | Concurrency suite for a fixed duration | `go test -race -count=1 -run Stress ./tests/...` | `scripts\stress.ps1` | Not tested |
| `ci` | Everything CI runs, in order | `make fmt-check vet lint test-race sqlc-check` | `scripts\ci.ps1` runs the same steps | Not tested |
| `clean` | Remove build output | `rm -rf bin coverage*` | `Remove-Item -Recurse -Force bin, coverage* -ErrorAction SilentlyContinue` | Not tested |

Rule: `fmt` changes files and must never run inside `ci`. `fmt-check` must never change files.

---

## Repository layout (target)

```
core-banking-ledger-engine/
├── cmd/
│   ├── api/main.go               # config, logger, pool, privilege guard, server, shutdown
│   ├── migrate/main.go           # migrator role, SET ROLE ledger_owner, goose library, ownership audit
│   └── reconcile/main.go         # READONLY DSN, read-only checks
├── internal/
│   ├── config/
│   ├── ledger/                   # pure domain: money, bounds, transition table, error codes
│   ├── service/                  # ownership pre-check, outcome mapping, retry
│   ├── store/                    # pgx pool, session settings, SQLSTATE classification
│   │   └── db/                   # sqlc GENERATED, do not edit
│   ├── http/
│   ├── observability/
│   └── store/dbtest/             # database invariant tests (Phase 3)
├── db/
│   ├── migrations/               # goose SQL, 0001..., no OWNER TO, no SET ROLE
│   └── queries/                  # sqlc query files
├── deploy/postgres/init-roles.sh # bootstrap as postgres: roles, schema, default privileges
├── scripts/                      # PowerShell equivalents of Makefile targets
├── api/openapi.yaml              # Phase 6
├── tests/                        # black-box HTTP, concurrency, statement, reconciliation tests
├── docs/                         # architecture.md, implementation-plan.md, later verification.md
├── sqlc.yaml
├── Dockerfile
├── compose.yaml
├── .env.example
├── .gitignore
├── Makefile
├── .github/workflows/ci.yml      # Phase 6
└── README.md                     # Phase 7
```

---

## Phase 2: Foundation

**Goal:** a runnable skeleton, bootstrapped roles, migration flow with the correct owner, sqlc
generation, and Compose.

### Deliverables

1. **Docker check first.** Confirm the Docker engine is running (`docker info`). Record the result in
   `docs/verification.md`. Phase 2 does not start until this passes.
2. `go.mod` with the pinned toolchain line. Pins for pgx, goose library, sqlc, staticcheck, and govulncheck,
   each checked against the two-week rule.
3. `internal/config`: validated variables: `APP_ENV`, `APP_AUTH_MODE`, `HTTP_ADDR`, `DATABASE_URL` (app),
   `DATABASE_MIGRATE_URL` (migrator), `DATABASE_READONLY_URL` (reconcile), `LOG_LEVEL`, `DB_MAX_CONNS`,
   `REQUEST_TIMEOUT`. Refuses `APP_ENV=production` with `APP_AUTH_MODE=development`. Unit test per rule.
4. `internal/store` pool with `AfterConnect` applying `search_path = ledger`, `lock_timeout = '3s'`,
   `statement_timeout = '5s'`, and `idle_in_transaction_session_timeout = '10s'` on every connection.
5. `internal/observability`: slog handler, request-ID middleware, metrics registry.
6. `cmd/api`: HTTP server with timeouts, `/healthz`, `/readyz`, graceful shutdown.
7. `db/migrations/0001_init.sql`: creates nothing in the ledger. goose manages its version table.
8. `cmd/migrate`:
   - Connects with `DATABASE_MIGRATE_URL`.
   - Runs `SET ROLE ledger_owner` in an `AfterConnect` hook, so it applies to every connection.
   - Calls the goose library for `up`, `down`, and `status`.
   - Runs the ownership audit (section 4 below) after `up` and `down`. Fails with exit 1 on mismatch.
9. `deploy/postgres/init-roles.sh`, run once by the Compose init on a fresh volume. Implements architecture §15.2 steps 1 to 7 with passwords from environment variables. Idempotent on re-run, or it fails loudly.
10. `sqlc.yaml`: schema from `db/migrations`, queries from `db/queries`, output `internal/store/db`, `uuid` → `github.com/google/uuid.UUID`, `timestamptz` → `time.Time`.
11. `Dockerfile`: multi-stage, `golang:1.26` build, distroless non-root runtime, `CGO_ENABLED=0`.
12. `compose.yaml`: `postgres` (named volume, `pg_isready` healthcheck, host port `5433`, mounts `deploy/postgres/init-roles.sh`), `migrate` (one-shot, migrator DSN), `api` (app DSN, starts after migrate completes).
13. `.env.example` (placeholders only), `.gitignore`.
14. `Makefile` and `scripts\*.ps1` per the command contract.
15. `git init` on `main`, and the first commit `chore: scaffold go module, config and health endpoints`, **after** the git identity is confirmed (architecture §17.1, item 13).

### Acceptance criteria

- [ ] Docker engine check recorded as running in `docs/verification.md`.
- [ ] `make fmt-check vet` (or `scripts\fmt-check.ps1` and `go vet ./...`) passes, with exit codes recorded.
- [ ] `go test ./internal/config/...` passes, one test per validation rule, including the production-with-development-auth refusal.
- [ ] `docker compose up -d postgres` reaches `healthy` on a fresh volume.
- [ ] Bootstrap test: after the init script, `pg_roles` shows the four roles with the attributes in architecture §15.1. `pg_auth_members` shows exactly `ledger_migrator` in `ledger_owner` with `inherit_option = false`, `set_option = true`.
- [ ] `ledger` schema owner is `ledger_owner` (`pg_namespace`).
- [ ] `migrate up` on an empty database succeeds. `migrate status` lists all as applied. A second `up` is a no-op.
- [ ] `migrate down` then `up` returns to the same state.
- [ ] `sqlc generate` run twice produces identical output (`sqlc-check` passes).
- [ ] `/healthz` returns 200. `/readyz` returns 200 with the database up and 503 with it stopped.
- [ ] SIGTERM during a slow in-flight request lets it finish within 15 s, then exits 0.
- [ ] No log output contains any DSN or password, checked by grepping logs of a run.
- [ ] Startup guard tests: the API refuses to start when `DATABASE_URL` connects as `ledger_owner`, `ledger_migrator`, `postgres`, or a role that owns an object in `ledger`. One test per case.
- [ ] `ledger_app` cannot `SET ROLE ledger_owner`, `SET ROLE ledger_migrator`, or `SET SESSION AUTHORIZATION postgres` (each `42501`).
- [ ] The migrator without `SET ROLE` cannot `CREATE TABLE ledger.probe` (`42501`). With `SET ROLE ledger_owner` it can, and the table is owned by `ledger_owner`.
- [ ] Verified: goose library creates its version table in `ledger` owned by `ledger_owner`. If it does not, the design in architecture §15.3 is revised before Phase 3.

---

## Phase 3: Ledger core (schema, guards, functions)

**Goal:** the accounting model, every database-enforced invariant in architecture §5 and §9, the internal
and public functions, and catalog-level privilege checks, all proven before any HTTP endpoint moves money.

### Deliverables

1. Migrations (each with a goose `Down`; none contain `OWNER TO`, `SET ROLE`, or `SET SESSION AUTHORIZATION`):
   - `0002_currencies_customers_ledger.sql`: `currencies` (seed `NGN`, exponent 2), `customers`, `ledger_accounts` (with `customer_owned`, `is_settlement_clearing`, the partial unique index), seed `NGN-SETTLEMENT-CLEARING` (`ASSET`, `DEBIT`, `is_settlement_clearing = true`).
   - `0003_accounts.sql`: `accounts` with composite FK, balance CHECK `[0, 10^13]`, `last_posted_at`, status CHECK, closed-with-balance CHECK, `balance_minor = 0 OR last_posted_at IS NOT NULL`.
   - `0004_journal_and_audit.sql`: `journal_transactions`, `journal_entries` (identity `seq`, default cache, amount CHECK `[1, 10^12]`, `balance_after_minor` CHECK `[0, 10^13]`), `idempotency_keys` (no response body columns; regex key CHECK; outcome and nullability CHECKs; `UNIQUE (customer_id, idempotency_key)`), `audit_events`, the reversal partial unique index, indexes `(account_id, seq)` and `(journal_transaction_id)`.
   - `0005_guard_triggers.sql`: TRG-1 to TRG-6, `ENABLE ALWAYS`, all trigger functions with pinned `search_path`.
   - `0006_balance_triggers.sql`: `assert_balanced` (2 to 10 entries, numeric sums, one currency, one entry per account), TRG-7 and TRG-8 as deferred constraint triggers, `ENABLE ALWAYS`.
   - `0007_functions_internal.sql`: `post_journal` and `build_reversal_entries`. Owned by `ledger_owner`, `SECURITY DEFINER`, `search_path = ledger, pg_catalog`. No application EXECUTE grant.
   - `0008_functions_public.sql`: `submit_money_request` (idempotency state machine, architecture §7.3), `create_account`, `change_account_status`. Same security attributes. Public functions raise the `LG` codes in architecture §5.6.
   - `0009_grants.sql`: `REVOKE ALL` from `PUBLIC` on every ledger object. Grants: `ledger_app` gets `USAGE` on schema `ledger`, `SELECT` on ledger tables, `INSERT` on `customers`, and `EXECUTE` on the three public functions. `ledger_readonly` gets `USAGE` and `SELECT`. Nothing else.
2. `internal/ledger` (pure Go):
   - `Money` (int64 minor units), overflow-checked add and subtract, bounds `[1, AMOUNT_MAX]` for entries and `[0, BALANCE_MAX]` for balances.
   - `Currency` lookup for NGN. Rejects other codes.
   - `Posting` validation: 2 to 10 entries, debit and credit sums equal, one currency, one entry per account.
   - `AccountStatus` transition table, shared by `change_account_status` (checked by a parity test).
   - Error-code table mapping `LG` codes to API codes and HTTP statuses (architecture §5.6).
   - Table-driven unit tests for each rule.
3. `internal/store/dbtest`: database tests against a PostgreSQL built from empty by the migrations. Setup uses `ledger_migrator` with `SET ROLE ledger_owner`. App-role checks use `ledger_app`.

### Acceptance criteria

- [ ] `go test -race ./internal/ledger/...` passes, and this run contains at least one test that exercises a goroutine (so it is a real race test).
- [ ] `migrate up` on an empty database, then `dbtest`, passes. Each named test below appears in `go test -v` output.

| Test | Asserts |
|---|---|
| `TestCatalogOwnership` | `pg_class`, `pg_proc`, `pg_namespace` for `ledger`: every owner is `ledger_owner`. No object owned by `ledger_migrator`, `ledger_app`, or `ledger_readonly`. |
| `TestCatalogRolesAndMemberships` | Role attributes and `pg_auth_members` match architecture §15.4 exactly. |
| `TestCatalogFunctionAttributes` | Posting and trigger functions are `SECURITY DEFINER` where required, with `proconfig` containing `search_path=ledger, pg_catalog`. `pg_default_acl` revokes `PUBLIC` EXECUTE. |
| `TestEffectivePrivilegeMatrix` | `has_table_privilege` and `has_function_privilege` as `ledger_app` match architecture §15.4 exactly. `post_journal` and `build_reversal_entries` are not executable by `ledger_app`. |
| `TestAppRoleCannotEscalate` | As `ledger_app`: `SET ROLE ledger_owner`, `SET ROLE ledger_migrator`, `SET SESSION AUTHORIZATION postgres`, `CREATE ROLE`, `CREATE TABLE ledger.probe`, `ALTER TABLE ledger.accounts OWNER TO ledger_app`, `DROP TABLE ledger.accounts`. Each `42501`. |
| `TestMigratorWithoutSetRoleCannotDDL` | As `ledger_migrator` without `SET ROLE`: `CREATE TABLE ledger.probe` → `42501`. |
| `TestMigratorWithSetRoleOwnsResult` | With `SET ROLE ledger_owner`, the same `CREATE TABLE` succeeds, and the table is owned by `ledger_owner`. |
| `TestMigrationOwnershipAudit` | `cmd/migrate` audit fails when a test deliberately creates an object owned by `ledger_migrator`, and passes on a clean schema. |
| `TestPostJournalBalancesAndBalanceAfter` | Valid posting commits. `balance_after_minor` and projection match. |
| `TestDeferredBalanceFailsAtCommit` | `BEGIN`; insert header; insert one unbalanced entry; `COMMIT` fails with `LG020`; zero rows persist. |
| `TestLoneEntryAutocommitFails` | A single entry in autocommit fails at its own commit. |
| `TestEntryCountBounds` | 1 entry and 11 entries each fail at COMMIT with `LG020`. Direct insert outside a posting: `LG002`. |
| `TestOwnerAppendWithoutMarkerRejected` | Owner INSERT of an entry into a committed transaction, no marker → `LG002`. |
| `TestOwnerAppendWithMarkerIsCharacterization` | Owner sets the marker by hand and appends a balanced pair → **succeeds**. Records the limit in architecture §5.5. |
| `TestUpdateDeleteTruncateBlocked` | Owner UPDATE, DELETE, TRUNCATE on ledger and audit tables → `LG001`. App → `42501`. |
| `TestReplicationRoleDoesNotBypassGuards` | As superuser with `session_replication_role = replica`, owner UPDATE → `LG001`. |
| `TestDirectBalanceUpdateBlocked` | App → `42501`. Owner → `LG003`. |
| `TestAccountDeleteBlocked` | Owner DELETE on `accounts` → `LG001`. |
| `TestEntryShapeMismatches` | Customer entry with NULL `account_id`, or system entry with `account_id`, → `LG014`. A system entry to a non-clearing ledger account → `LG014`. |
| `TestCurrencyMismatchRejected` | Entry currency differs from ledger or header → `LG011` or FK error. |
| `TestNegativeAndOverMaxBalanceRejectedByCheck` | Balance `-1` or `10^13 + 1` directly → `23514`. |
| `TestAmountBoundsByCheck` | Direct entry amounts `0`, `-1`, `10^12 + 1` → `23514`. |
| `TestOneCustomerEntryPerAccount` | Two customer entries for one account in one posting → rejected by `assert_balanced` at COMMIT (`LG020`). |
| `TestEmailMustBeLowercase` | Insert of `Mixed@Example.test` → `23514`. |
| `TestSecondReversalRowRejected` | Second row with the same `reversal_of_id` → `23505`. |
| `TestIdentityCacheIsOne` | `pg_sequences.cache_size = 1` for each identity sequence. |
| `TestMigrationRoundTrip` | `down` to zero, then `up`: `pg_dump --schema-only` identical. |

- [ ] Every database-enforced invariant in architecture §5.4 and §9 maps to at least one test above.
- [ ] The unbalanced-posting test fails at COMMIT, not at `INSERT`.

---

## Phase 4: Financial operations

**Goal:** deposits, withdrawals, and transfers through `submit_money_request`, with idempotency, bounds,
retries, and concurrency tests.

### Deliverables

1. `db/queries/*.sql` (sqlc): reads (accounts, customers, journal and idempotency rows for replay) and calls to `submit_money_request`, `create_account`, `change_account_status`. No query writes balances or journal rows directly.
2. `internal/service`:
   - `Deposit`, `Withdraw`, `Transfer`: ownership pre-check, then **one** `submit_money_request` call per attempt.
   - Entries built in canonical order (debit before credit, then account ID) so the fingerprint is stable.
   - Outcome mapping: `COMPLETED` and `REJECTED` to HTTP using architecture §5.6. `KEY_REUSED` to `422`.
   - Replay bodies rebuilt from journal rows and the customer entry's `balance_after_minor`.
   - Retry on `40P01` and `40001`: up to 3 attempts with jittered backoff, same key.
3. `internal/http`: handlers for money-moving routes. `Idempotency-Key` required; invalid syntax → `400 INVALID_IDEMPOTENCY_KEY`. Error mapping from the closed enum.
4. Black-box integration tests in `tests/` (real HTTP server, real database), each named:
   - `TestDepositWithdrawTransferProjections`: balances and `balance_after` correct.
   - `TestWithdrawOverBalanceStoredAndReplayed`: `422 INSUFFICIENT_FUNDS`; key stored `REJECTED`; replay returns the same status and body under replay-equality rule R1 (architecture §13), with its own `X-Request-ID` and `Idempotent-Replayed: true`; zero journal rows.
   - `TestTransientFailureStoresNothing`: run a money request with `SET LOCAL statement_timeout` tiny enough to cancel mid-function (SQLSTATE `57014`). Assert journal, audit, and key rows are unchanged. A retry with the same key posts once.
   - `TestSameKeySamePayloadReplays`: one journal transaction. The second response has `Idempotent-Replayed: true`, a new `X-Request-ID`, and a body identical to the first under rule R1. The test compares status, body, and header set separately, and checks that the audit trail holds one event with the original request ID.
   - `TestRequestIdNotInReplayEquality`: an error replay carries the replay request's ID in `error.request_id`, while every other body field matches the original.
   - `TestSameKeyDifferentPayloadRefused`: `422 IDEMPOTENCY_KEY_REUSED`; nothing written.
   - `TestSameKeyOtherRouteRefused`: same key on a different kind is `KEY_REUSED`.
   - `TestMissingKeyRejected`: money route without the header → `400`; nothing written.
   - `TestSelfTransferRejected`: `422 INVALID_POSTING`; nothing written.
   - `TestCurrencyMismatchRejected`: `422 CURRENCY_MISMATCH`; nothing written.
   - `TestEachInvalidAccountStateRejected`: `FROZEN` and `CLOSED` for each money route → `422 ACCOUNT_NOT_ACTIVE`, stored.
   - `TestCustomerDuplicateEmailRejected`: `409 EMAIL_EXISTS`.
   - `TestAccountCreationNotIdempotent`: two calls create two accounts. Documents the limitation (architecture §7.1).
   - `TestStatusChangeIdempotent`: same status returns `200` and writes no audit event.
   - `TestStatusTransitionParity`: one shared transition table, run against `ledger.AccountStatus` and `change_account_status`.
5. **Atomic bound-rejection tests** (architecture §9.5), each asserting zero journal rows, unchanged balances, and the key state in §7.4:
   - `TestAmountZeroRejected`, `TestAmountAboveMaxRejected`, `TestEntryCountOverMaxRejected`
   - `TestDepositOverBalanceMaxRejected`, `TestTransferDestinationOverMaxRejected`
   - `TestReversalOverBalanceMaxRejected` (Phase 5 dependency; run there)
   - `TestDirectBalanceAboveMaxBlocked`, `TestDirectEntryAmountBlocked`
   - `TestNonClearingSystemAccountBlocked`
6. **Direct-call tests** as `ledger_app` against `submit_money_request`: each case in architecture §8.5, plus:
   - `TestAppCannotCallPostJournal`: `EXECUTE` denied (`42501`).
   - `TestAppCannotCallBuildReversalEntries`: `EXECUTE` denied (`42501`).
   - `TestAppCannotWriteIdempotencyDirectly`: INSERT denied (`42501`).
7. **Concurrency tests** (`tests/concurrency_test.go`). Each asserts invariants, not only status codes:
   - `TestConcurrentWithdrawalsNoOverdraft`: 100 goroutines withdraw ₦10 from ₦500. Exactly 50 succeed; balance 0; debits sum to ₦500; 50 journal transactions.
   - `TestConcurrentTransfersConserveMoney`: 200 goroutines transfer among 10 accounts. Money conserved; no negative balance; every transaction balances; every projection equals its journal sum and last `balance_after`.
   - `TestPerAccountOrderingClaim`: after the same run, for each account, `seq` order equals `posted_at` order, and `balance_after` steps by each entry's signed amount.
   - `TestClearingIdentityHolds`: after the same run, clearing net debit equals the sum of customer balances.
   - `TestSameKeyConcurrentDeposits`: 100 goroutines, one key. One journal transaction; balance credited once.
   - `TestSameKeyConcurrentTransfers`: 50 goroutines, one key. One transfer.
   - `TestOpposingTransfersNoDeadlockToClient`: A→B and B→A, repeated 500 times under `-race`. No deadlock error reaches the client.

### Acceptance criteria

- [ ] `go test -race -count=3 ./tests/...` passes.
- [ ] Every test named above passes, with names visible in `go test -v`.
- [ ] `TestTransientFailureStoresNothing` shows no residual rows in journal, audit, or idempotency tables.
- [ ] Concurrency tests check the invariants named above, not only HTTP status.
- [ ] No `float64` or `float32` appears in any money path. Checked by `grep` in the review step and by a test that the money type rejects float-formatted input.

---

## Phase 5: Reversals, statements, and reconciliation

**Goal:** reversals through `submit_money_request`, statements and history with sequence-bounded cursors and
the edge cases in architecture §12.7, and read-only reconciliation.

### Deliverables

1. `POST /transactions/{id}/reversals` with required `reason`. Calls `submit_money_request` with kind `REVERSAL`. Service ownership pre-check. Same idempotency rules as Phase 4.
2. Statement and history queries (architecture §12):
   - First request computes `f` and `t` in one statement (§12.3).
   - Opening and closing balances from `balance_after_minor` at `f` and `t`.
   - Cursor encodes `{v, a, f, t, after, from, to}` and is validated in the order in §12.6.
   - `GET /accounts/{id}/statement`, `GET /accounts/{id}/transactions`. Page size default 50, maximum 200.
   - No database transaction spans HTTP requests.
3. `GET /transactions/{id}`: entries, reversal links, audit summary. Visible only to involved owners; otherwise `404`.
4. `cmd/reconcile` using `DATABASE_READONLY_URL`. Runs the checks in architecture §6.5 (including the clearing identity). Prints one JSON line per discrepancy. Exit codes: 0 clean, 2 discrepancies, 1 error. Writes nothing.
5. **Reversal tests** (architecture §11):
   - `TestReverseDepositNothingMoved`: allowed; balance zero.
   - `TestReverseDepositAfterWithdrawalRefused`: `REJECTED LG012`; nothing written.
   - `TestReverseWithdrawalAllowed`: customer credited back.
   - `TestReverseTransferAfterDestinationSpentRefused`: `REJECTED LG012`.
   - `TestReverseTransferDestinationHoldsFunds`: allowed; both sides correct.
   - `TestReverseTransferAfterSourceClosedRefused`: `REJECTED LG010`.
   - `TestReverseOnFrozenAccountRefused`: `REJECTED LG010`; allowed after unfreezing.
   - `TestReverseOfReversalRefused`: `REJECTED LG016`.
   - `TestReverseOverBalanceMaxRefused`: `REJECTED LG030`; nothing written (architecture §9.5).
   - `TestConcurrentReversalsDifferentKeys`: 20 goroutines, different keys. Exactly one `COMPLETED`; 19 stored `REJECTED LG013`.
   - `TestConcurrentReversalsSameKey`: 20 goroutines, one key. One reversal; the rest replay.
   - `TestOriginalRowsUnchanged`: entries, headers, and audit events of the original are byte-identical before and after each reversal, by checksum.
6. **Statement tests** (architecture §12.3 and §12.7):
   - `TestBoundaryInclusiveUTCEndOfDay`: an entry at `2026-03-10T23:59:59.999999Z` is in `to=2026-03-10` and not in `from=2026-03-11`.
   - `TestBoundaryInclusiveUTCStartOfDay`: an entry at `2026-03-11T00:00:00Z` is in `from=2026-03-11` and not in `to=2026-03-10`.
   - `TestSingleDayRange`: `from = to` returns exactly that UTC day.
   - `TestInvalidDateRange`: `from > to` → `422 INVALID_DATE_RANGE`. `2026-02-30` → `400 INVALID_DATE`.
   - `TestOpeningAndClosingBalances`: opening equals `balance_after` at `f`; closing equals `balance_after` at `t`; each row's running balance is consistent.
   - `TestSnapshotAcrossRequests`: page 1 of a series; then 50 new postings to the same account; page 2 has no new entries and the same `closing_balance_minor` as page 1. A new first request shows the new entries.
   - `TestInFlightTransferInvisible`: in one session, `BEGIN` and run a transfer between A and B without committing. Statements on A and on B exclude both legs. `COMMIT`. Statements on A and B still exclude it in the earlier series, and include it in a new series.
   - `TestRollbackAfterSequenceAllocation`: a posting that allocates `seq` values and then rolls back leaves a gap. The statement row count equals committed entries, and running balances are consistent. The test does not assume contiguous `seq`.
   - `TestEmptyAccountStatement`: zero items; opening and closing 0; no `next_cursor`.
   - `TestEmptyDateRangeInActiveAccount`: zero items; opening equals closing.
   - `TestRangeBeforeFirstEntry`: zero items; opening 0.
   - `TestUnionOfPagesEqualsSnapshot`: no duplicates, no gaps, for the snapshot.
7. **Cursor and ownership tests** (architecture §12.6):
   - `TestCursorWrongAccountRejected`: `400 INVALID_CURSOR`.
   - `TestCursorOutOfRangeRejected`: `after` outside `[f, t]` → `400 INVALID_CURSOR`.
   - `TestCursorOversizedOrMalformedRejected`: over 512 bytes, bad base64, bad JSON, `v` unknown → `400 INVALID_CURSOR`.
   - `TestCursorParamsMismatchRejected`: `from` in cursor differs from request → `400 INVALID_CURSOR`.
   - `TestMissingIdentityUnauthorized`: no identity → `401`.
   - `TestNonOwnerAllRoutesNotFound`: history, statement, transaction detail → `404`.
   - Cursor tampering that stays within an owned account is accepted; it exposes no other account.
8. **Reconciliation tests**:
   - `TestReconcileCleanDatabase`: exit 0; no output lines.
   - `TestReconcileProjectionDrift`: as owner, with `ALTER TABLE ledger.accounts DISABLE TRIGGER` in the test only, set `balance_minor` directly. Reconcile reports the account, expected and observed values, and delta. Exit 2. Checksums unchanged.
   - `TestReconcileChainDrift`: owner edits one `balance_after_minor` with triggers disabled. Reconcile reports the chain break at that entry.
   - `TestReconcileUnbalancedTransaction`: owner edits one amount with triggers disabled. Reconcile reports the unbalanced transaction and the global mismatch.
   - `TestReconcileClearingIdentityDrift`: owner edits the clearing side. Reconcile reports the identity mismatch.
   - `TestReconcileReadOnlyRole`: `cmd/reconcile` connects as `ledger_readonly`, and an attempted write is refused (`42501`).

### Acceptance criteria

- [ ] Every test named in deliverables 5 to 8 passes, with names in `go test -v` output.
- [ ] The in-flight and rollback tests use real PostgreSQL visibility and real sequence allocation, with no mocks.
- [ ] Reconcile's tamper tests detect each injected discrepancy and leave the database unchanged, by checksum.
- [ ] Authorization tests cover every account-scoped and transaction-scoped route.

---

## Phase 6: Hardening

**Goal:** observability, API documentation, security review, CI.

### Deliverables

1. Metrics wired end to end (architecture §14). A test asserts that no metric label contains an account ID, transaction ID, or amount.
2. Body-size limit (oversized body → `413`) and request-timeout tests (slow handler → `503`).
3. Database failure tests: terminate the backend during a call with `pg_terminate_backend` from a helper. Assert nothing is stored.
4. `api/openapi.yaml` (OpenAPI 3.1): every route in architecture §13 with error codes and the `Idempotency-Key` and `X-Request-ID` headers. A test compares the registered routes with the spec. Linted in CI with a pinned linter.
5. `.github/workflows/ci.yml`: runs the steps of `make ci` (`fmt-check`, `vet`, `lint`, `test-race`, `sqlc-check`) against a PostgreSQL service container with migrations applied. `fmt` is not in CI.
6. `docs/security-review.md`: SQL injection surface, secret logging, error leakage, authorization gaps, owner-level limitations (architecture §5.5), and a `SECURITY DEFINER` review of each function.
7. Least-privilege test as `ledger_app`: the privilege matrix from Phase 3, plus one attempt per forbidden statement class.
8. `make stress` (`scripts\stress.ps1`): concurrency suite for a fixed duration. Results recorded in the README.

### Acceptance criteria

- [ ] `make ci` (or `scripts\ci.ps1`) passes locally, with exit codes recorded.
- [ ] `govulncheck ./...` reports no reachable vulnerabilities, or each finding is documented.
- [ ] OpenAPI lint passes, and the route-enumeration test passes.
- [ ] Least-privilege test passes.
- [ ] `docs/security-review.md` records a finding and disposition for every item in deliverable 6.

---

## Phase 7: Delivery

**Goal:** a reader can clone the repository and reproduce everything from the README.

### Deliverables

1. `README.md`: the 15 sections of the requirement, the architecture diagram, design decisions linking architecture §16, known limitations (architecture §17.2), and what the project does not provide.
2. The command contract documented, with both Makefile and PowerShell forms.
3. `docs/examples.http` or a curl script, with placeholder values only.
4. Clean-setup verification: follow the README verbatim in a fresh clone. Record the output.
5. `docs/verification.md`: every quality command, its exit code, and any known failures, verbatim.

### Acceptance criteria

- [ ] Fresh clone → `docker compose up` → migrations → API responds → example requests succeed, using only the README.
- [ ] `make ci` (or `scripts\ci.ps1`) succeeds.
- [ ] `docs/verification.md` lists each command and its actual result.
- [ ] `git ls-files` contains no secrets, binaries, or local data.

---

## Commit strategy

Conventional Commits, one milestone per commit:

- `chore: scaffold go module, config and health endpoints` (Phase 2)
- `chore(db): add role bootstrap and migration ownership flow` (Phase 2)
- `feat(db): add currencies, customers and ledger account schema` (Phase 3)
- `feat(db): add accounts, journal and idempotency schema` (Phase 3)
- `feat(db): guard posted history with immutability triggers` (Phase 3)
- `feat(db): enforce balanced journals with deferred triggers` (Phase 3)
- `feat(db): add money-moving function with idempotency` (Phase 3)
- `feat(db): add least-privilege grants and catalog tests` (Phase 3)
- `feat(ledger): add balanced posting and bounds domain model` (Phase 3)
- `feat(service): implement deposits, withdrawals and transfers` (Phase 4)
- `test(concurrency): add invariant tests for overdraft, transfers and idempotency` (Phase 4)
- `feat(reversal): add compensating reversals under funds and state rules` (Phase 5)
- `feat(statement): add sequence-bounded history and statements` (Phase 5)
- `feat(reconcile): add read-only balance, chain and clearing reconciliation` (Phase 5)
- `feat(observability): add metrics and request correlation` (Phase 6)
- `ci: add github actions workflow` (Phase 6)
- `docs: add readme, openapi specification and verification report` (Phase 7)

Nothing is pushed. No remote is configured unless you ask.

---

## Final verification

Each phase records the commands it ran and their exit codes in `docs/verification.md`. The final set is:

```bash
make ci                 # fmt-check, vet, lint, test-race, sqlc-check
make migrate-up         # as migrator, SET ROLE ledger_owner, ownership audit
make migrate-status
make reconcile          # read-only, as ledger_readonly
make stress
```

PowerShell (Windows without `make`):

```powershell
powershell -NoProfile -ExecutionPolicy Bypass -File scripts\ci.ps1
powershell -NoProfile -ExecutionPolicy Bypass -File scripts\migrate-up.ps1
```

Items not yet run are marked as such in the command contract. They become "verified" only when their
recorded exit code is 0.

---

## Approvals

The canonical approval checklist is [architecture.md §17.1](architecture.md#171-decisions-requiring-approval).
This plan does not repeat it. Phase 2 starts only after every item there has an explicit response
(approve as stated, or specify a change). Silence is not approval.

Accepted MVP risks are in [architecture.md §17.2](architecture.md#172-risks-accepted-for-the-mvp).
