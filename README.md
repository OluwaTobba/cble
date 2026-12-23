# Core Banking Ledger Engine

A double-entry ledger service in Go and PostgreSQL: accounts, deposits, withdrawals, transfers, reversals,
statements, and a reconciliation command. Money is integer minor units. The database, not only the application,
enforces the invariants that protect money.

> **This is an educational portfolio project. It is not a banking product and it is not safe to run with real money
> or real customers.** See [Known limitations](#15-known-limitations-and-future-improvements) for what it does not
> provide, including real-world banking compliance, settlement integration, fraud monitoring, and production
> security certification.

## Contents

1. [Purpose and scope](#1-purpose-and-scope)
2. [Architecture and component responsibilities](#2-architecture-and-component-responsibilities)
3. [Accounting model and debit/credit conventions](#3-accounting-model-and-debitcredit-conventions)
4. [Database schema and invariants](#4-database-schema-and-invariants)
5. [Transaction lifecycle](#5-transaction-lifecycle)
6. [Concurrency-control strategy](#6-concurrency-control-strategy)
7. [Idempotency behaviour](#7-idempotency-behaviour)
8. [Reversal semantics](#8-reversal-semantics)
9. [API endpoint reference](#9-api-endpoint-reference)
10. [Local setup](#10-local-setup)
11. [Environment configuration](#11-environment-configuration)
12. [Migration and code-generation workflow](#12-migration-and-code-generation-workflow)
13. [Testing instructions](#13-testing-instructions)
14. [Example API requests](#14-example-api-requests)
15. [Known limitations and future improvements](#15-known-limitations-and-future-improvements)

Also: [engineering decisions](#engineering-decisions), [project layout](#project-layout), [CI](#continuous-integration),
and [documents](#documents).

---

## 1. Purpose and scope

The project shows how to build the money-moving core of a bank so that correctness does not depend on every caller
behaving. It covers:

- Customers and single-currency (NGN) accounts, with `ACTIVE`, `FROZEN` and `CLOSED` states.
- Deposits, withdrawals, transfers, and compensating reversals.
- Idempotent money-moving requests, safe under retries and concurrent duplicates.
- Immutable, balanced journal entries; a maintained balance projection; per-account statements and history.
- A read-only reconciliation command that reports drift and never repairs it.
- Structured logs, Prometheus metrics, an OpenAPI 3.1 specification, and CI.

Out of scope: real authentication, multiple currencies or FX, fees, holds and authorizations, interest, card or
payment-network integration, and anything regulated. The full scope is in [`docs/architecture.md`](docs/architecture.md) section 1.

## 2. Architecture and component responsibilities

```mermaid
flowchart LR
    Client[REST client] -->|JSON over HTTP| API

    subgraph API[cmd/api process: role ledger_app]
        MW[Middleware: request ID, logging, metrics, timeout, body limit, dev identity]
        H[internal/http: parse, shape validation, error mapping]
        S[internal/service: ownership pre-check, retry, outcome mapping]
        L[internal/ledger: pure domain rules, no I/O]
        ST[internal/store: pgx pool, sqlc-generated calls]
        MW --> H --> S
        S --> L
        S --> ST
    end

    ST -->|EXECUTE submit_money_request and read queries only| PG[(PostgreSQL 17, schema ledger)]
    MIG[cmd/migrate: role ledger_migrator, SET ROLE ledger_owner] --> PG
    REC[cmd/reconcile: role ledger_readonly] --> PG
```

| Component | Responsibility |
|---|---|
| `cmd/api` | Wires configuration, logger, pool, service and HTTP server. Refuses to start under a privileged database role. |
| `internal/http` | Routing, body limits, `Idempotency-Key` presence, shape validation, error and outcome mapping. No SQL. |
| `internal/service` | Use cases. Ownership pre-check, retry on deadlock, mapping database outcomes to API errors. Does not decide financial outcomes. |
| `internal/ledger` | Pure rules: money type, currency whitelist, bounds, account state machine, error-code table. Imports nothing from the project and does no I/O. |
| `internal/store` | pgx pool and per-connection session settings, SQLSTATE classification, sqlc-generated calls. |
| `db/migrations` | Schema, triggers, functions and grants. Applied only by `cmd/migrate`. |
| `cmd/migrate` | Connects as `ledger_migrator`, switches to `ledger_owner`, runs goose migrations, audits ownership. |
| `cmd/reconcile` | Read-only drift report as `ledger_readonly`. Exit 0 clean, 2 discrepancies, 1 error. |

Dependencies point one way: `http → service → (ledger, store)`. Rules that protect financial state live in the
database as well as in Go, because a service bug must not be able to corrupt money (decision D14).

## 3. Accounting model and debit/credit conventions

- Every posting is a **journal transaction** of 2 to 10 **entries**. Each entry has a `direction` (`DEBIT` or
  `CREDIT`) and a positive `amount_minor`. Signs are never stored.
- Every journal transaction satisfies **sum(DEBIT) = sum(CREDIT)** in one currency.
- Each customer account has one ledger account of type `LIABILITY` (credit-normal). One system account,
  `NGN-SETTLEMENT-CLEARING` (type `ASSET`, debit-normal), stands for the outside world.
- A customer's balance is `SUM(CREDIT) - SUM(DEBIT)` over its ledger account.

| Operation (NGN 5,000 shown as 500,000 kobo) | Debit | Credit |
|---|---|---|
| Deposit into A | Settlement clearing | A |
| Withdrawal from A | A | Settlement clearing |
| Transfer A to B | A | B |
| Reversal | The original credit side | The original debit side |

Amounts are `BIGINT` minor units (kobo). There is no floating point anywhere in the money path. Bounds, enforced in
SQL: one entry amount at most 10¹² minor units, one account balance at most 10¹³, at most 10 entries per transaction.
Details: [`docs/architecture.md`](docs/architecture.md) sections 3 and 9.

## 4. Database schema and invariants

Tables (schema `ledger`): `customers`, `currencies`, `accounts`, `ledger_accounts`, `journal_transactions`,
`journal_entries`, `idempotency_keys`, `audit_events`. Ten goose migrations in [`db/migrations`](db/migrations).

The journal is the source of truth. `accounts.balance_minor` is a projection written only by the posting function,
in the same transaction as the entries. `journal_entries.balance_after_minor` records the account balance after each entry.

| Invariant | Enforced by |
|---|---|
| Debits equal credits per journal transaction | Deferred constraint trigger, checked at commit |
| Posted rows are immutable (no `UPDATE` or `DELETE` on journal, entries, audit) | Guard triggers, `ENABLE ALWAYS` |
| Balance stays in `[0, 10¹³]`; no overdraft | `CHECK` plus a check under the account row lock |
| One reversal per original transaction | Partial unique index plus a lock on the original |
| Only `submit_money_request` can move money for `ledger_app` | Function grants; `post_journal` is internal |
| Currency, amount, entry-count and e-mail rules | `CHECK` constraints and function checks |
| The API cannot start as a superuser, owner, or migrator | Startup privilege guard |

The complete list, including what is enforced by constraints and what only by the posting function and
reconciliation, is in [`docs/architecture.md`](docs/architecture.md) sections 4, 5 and 15. Roles: `ledger_owner`
(owns objects, cannot log in), `ledger_migrator`, `ledger_app`, `ledger_readonly`.

## 5. Transaction lifecycle

One money-moving request is one HTTP request, one database transaction, and one call to `submit_money_request`:

1. The API checks shape and the `Idempotency-Key`, and checks that the caller owns the account (404 otherwise).
2. `submit_money_request` takes the idempotency advisory lock, then the row locks in a fixed order.
3. It checks account state, currency, funds and bounds, then writes the journal transaction, its entries, the
   balance projection, the idempotency record and the audit event.
4. Deferred triggers verify the balance rule at commit. Either every row is written or none is.
5. The response is built from the immutable rows. A business rejection (for example `INSUFFICIENT_FUNDS`) is stored
   as `REJECTED` under the key, so a retry gets the same answer.

There is no pending state. A transaction is `POSTED`, or `REVERSED` once a reversal references it (derived, not stored).
See [`docs/architecture.md`](docs/architecture.md) section 5.2.

## 6. Concurrency-control strategy

- **READ COMMITTED with explicit row locks**, taken in a fixed order: idempotency lock, then the original header
  for reversals, then customer accounts in ascending id. A fixed order means two requests cannot wait on each other in a cycle.
- **Per-account sequence.** Each account's entries get a strictly increasing `seq` assigned under its row lock, so
  statement order equals commit order.
- **Timeouts** on every connection: `lock_timeout` 3 s, `statement_timeout` 5 s, `idle_in_transaction_session_timeout` 10 s.
  A lock wait that times out returns `503 UNAVAILABLE` (retry with the same key). Exhausted deadlock retries return `503 CONTENTION`.
- **Why not SERIALIZABLE:** it turns most conflicts into client-visible retries without adding safety that explicit
  locks do not already provide (decision D5).

Concurrency tests cover simultaneous withdrawals (no overdraft), opposing transfers (no deadlock reaches the
client), concurrent reversals, and duplicate keys; see [Testing](#13-testing-instructions). The settlement clearing
account has no projection row, so deposits and withdrawals do not serialize on it (D29).

## 7. Idempotency behaviour

- Required on deposits, withdrawals, transfers and reversals (header `Idempotency-Key`, 1 to 255 printable ASCII characters).
- Scope is `(customer, key)`. The request's financial inputs are fingerprinted in SQL.
- **Same key, same request:** the original status and body are returned with `Idempotent-Replayed: true`. Nothing is posted twice, including under concurrent duplicates.
- **Same key, different request:** `422 IDEMPOTENCY_KEY_REUSED`; nothing is posted.
- **Rejections are stored too**, so a retry cannot succeed only because funds arrived later.
- The record stores references to immutable rows, not a response body. Replays rebuild the response from the journal.
- A replay equals the original in status and body, except `error.request_id`, which is per HTTP request.
- Customer and account creation are **not** idempotent (a repeated e-mail is `409 EMAIL_EXISTS`; a retried account
  creation can create a second empty account). Keys never expire.

## 8. Reversal semantics

- A reversal is a **new** transaction with mirrored entries, linked to the original. Nothing is edited or deleted.
- Eligible originals: deposits, withdrawals and transfers, once. A reason (1 to 280 characters) is required.
- A reversal asks one question: can every account it debits pay **now**? If funds have since moved, it is
  rejected (`INSUFFICIENT_FUNDS`) and the original history stays as it was. No partial reversals.
- Every touched account must be `ACTIVE`: a frozen or closed account blocks a reversal, so a freeze cannot be bypassed.
- Concurrent reversals of one original: exactly one succeeds; the other gets `ALREADY_REVERSED`.
- The caller must own at least one touched account.

Details and the scenario table: [`docs/architecture.md`](docs/architecture.md) section 11.

## 9. API endpoint reference

Base path `/api/v1`, JSON. The machine-readable contract is [`api/openapi.yaml`](api/openapi.yaml) (OpenAPI 3.1,
linted in CI, and checked against the registered routes and error codes by tests).

| Method | Path | Notes |
|---|---|---|
| POST | `/customers` | Create customer. No identity header needed. `409 EMAIL_EXISTS` on a duplicate. |
| GET | `/customers/{customer_id}` | Own customer only. |
| POST | `/accounts` | Create an account for the caller. |
| GET | `/accounts/{account_id}` | Account details. |
| GET | `/accounts/{account_id}/balance` | Projected balance. |
| PATCH | `/accounts/{account_id}/status` | `ACTIVE`, `FROZEN`, `CLOSED`. Closing needs a zero balance. |
| POST | `/accounts/{account_id}/deposits` | **`Idempotency-Key` required.** |
| POST | `/accounts/{account_id}/withdrawals` | **`Idempotency-Key` required.** |
| POST | `/transfers` | **`Idempotency-Key` required.** |
| POST | `/transactions/{transaction_id}/reversals` | **`Idempotency-Key` required.** |
| GET | `/accounts/{account_id}/transactions` | History, newest first, cursor pagination. |
| GET | `/accounts/{account_id}/statement` | UTC date range, opening and closing balances, cursor pagination. |
| GET | `/transactions/{transaction_id}` | Detail with entries; the counterparty is masked. |
| GET | `/healthz`, `/readyz` | Liveness, readiness (database ping). Not under `/api/v1`. |
| GET | `/metrics` | Prometheus text. **Not public: keep it off the internet.** |

Identity is the `X-Customer-ID` header (a UUID). Access to someone else's resource returns `404`, not `403`, so
account existence is not revealed. Every response carries `X-Request-ID`.

Errors share one shape, with a closed set of codes:

```json
{"error": {"code": "INSUFFICIENT_FUNDS", "message": "The request was not accepted.", "request_id": "…"}}
```

Common statuses: `201` posted; `400` malformed input (`INVALID_*`); `401 UNAUTHENTICATED`; `404 NOT_FOUND`;
`409` state conflicts (`ALREADY_REVERSED`, `NOT_REVERSIBLE`, `INVALID_TRANSITION`, `ACCOUNT_NOT_EMPTY`, `EMAIL_EXISTS`);
`413 PAYLOAD_TOO_LARGE`; `422` rejected by a business rule (`INSUFFICIENT_FUNDS`, `ACCOUNT_NOT_ACTIVE`,
`CURRENCY_MISMATCH`, `BALANCE_LIMIT_EXCEEDED`, `IDEMPOTENCY_KEY_REUSED`); `503 UNAVAILABLE` or `CONTENTION` (safe to
retry with the same key). The complete code-to-status table is in `api/openapi.yaml`.
Unexpected failures return a fixed `500 INTERNAL`; the cause goes to the log with the request ID, never to the client.

## 10. Local setup

**Requirements:** Docker with Compose v2. To run the Go commands outside Docker you also need Go 1.26 (the
toolchain `go1.26.12` is pinned in `go.mod` and downloaded automatically), and `make` if you use the Makefile.
Windows users can run the PowerShell scripts in `scripts/` instead of `make`.

**1. Clone and create `.env`.** The file holds local passwords, is git-ignored, and must never be committed. Use
letters and digits only: passwords are embedded in connection URLs.

```sh
git clone https://github.com/OluwaTobba/cble.git
cd cble
cp .env.example .env
```

Replace every `CHANGE_ME` in `.env` with a random value. One way (PowerShell):

```powershell
Copy-Item .env.example .env
$lines = Get-Content .env | ForEach-Object {
    if ($_ -match '^[A-Z_]+PASSWORD=CHANGE_ME') { $_ -replace 'CHANGE_ME[A-Za-z0-9_]*', (-join ((48..57) + (65..90) + (97..122) | Get-Random -Count 24 | ForEach-Object { [char]$_ })) } else { $_ }
}
$lines | Set-Content .env
```

**2. Start the stack.** This builds the images, starts PostgreSQL (roles are created on the first boot of an empty
volume), runs the migrations to completion, then starts the API.

```sh
docker compose up -d --build        # same as: make up
```

**3. Check it.**

```sh
curl http://127.0.0.1:8080/readyz   # {"status":"ready"} once migrations are done
```

The API listens on `127.0.0.1:8080` and PostgreSQL on `127.0.0.1:5433` (loopback only; the development identity
must not be reachable from a network). If a host port is taken, change `API_HOST_PORT` or `POSTGRES_HOST_PORT` in `.env`.

**4. Reconcile.** Compares journal-derived balances with the maintained ones. Read-only.

```sh
docker compose --profile tools run --rm reconcile    # exit 0 clean, 2 discrepancies, 1 error
```

**5. Stop.**

```sh
docker compose down          # keeps data
docker compose down -v       # also deletes the database volume (and re-runs role bootstrap next time)
```

### Command contract

Every Makefile target has a PowerShell equivalent where it can run natively. `make` is not required.

| Purpose | Makefile | PowerShell / plain command |
|---|---|---|
| Show targets | `make help` | n/a |
| Build binaries to `bin/` | `make build` | `go build -o bin/api ./cmd/api` (and `migrate`, `reconcile`) |
| Unit tests (DB tests skip) | `make test` | `go test ./...` |
| Race tests, 3 runs | `make test-race` | `go test -race -count=3 -p 1 ./...` |
| Database-backed tests | n/a | `scripts\test-db.ps1 [-Race] [-Count 3]` (see section 13) |
| Vet | `make vet` | `go vet ./...` |
| Format (writes) | `make fmt` | `scripts\fmt.ps1` |
| Format check (read-only) | `make fmt-check` | `scripts\fmt-check.ps1` |
| Lint and vulnerability scan | `make lint` | `scripts\lint.ps1` (staticcheck + govulncheck) |
| Regenerate sqlc | `make sqlc` | `sqlc generate` |
| Check sqlc output is current | `make sqlc-check` | `scripts\sqlc-check.ps1` |
| Lint the OpenAPI file | `make openapi-lint` | `scripts\openapi-lint.ps1` |
| Everything CI runs on the host | `make ci` | `scripts\ci.ps1` |
| Stress test (default 60 s) | `make stress STRESS_DURATION=300s` | `scripts\stress.ps1 -Duration 300s` |
| Container smoke test | `make smoke` | `sh scripts/smoke.sh` (Git Bash on Windows) |
| Migrations | `make migrate-up` / `migrate-down` / `migrate-status` | `go run ./cmd/migrate up` (needs `DATABASE_MIGRATE_URL`) |
| Reconcile | `make reconcile` | `go run ./cmd/reconcile` (needs `DATABASE_READONLY_URL`) |
| Start / stop the stack | `make up` / `make down` | `docker compose up -d --build` / `docker compose down` |

## 11. Environment configuration

Copy [`.env.example`](.env.example) to `.env`. Compose reads it; the containers receive only what they need.

| Variable | Used by | Meaning |
|---|---|---|
| `POSTGRES_SUPERUSER_PASSWORD` | postgres | Bootstrap superuser. Not used by the API. |
| `LEDGER_MIGRATOR_PASSWORD` | postgres, migrate | Password of `ledger_migrator`. |
| `LEDGER_APP_PASSWORD` | postgres, api | Password of `ledger_app`. |
| `LEDGER_READONLY_PASSWORD` | postgres, reconcile | Password of `ledger_readonly`. |
| `POSTGRES_HOST_PORT` | compose | Host port for PostgreSQL (default 5433, loopback). |
| `API_HOST_PORT` | compose | Host port for the API (default 8080, loopback). |

Settings the containers receive from `compose.yaml`, which you only touch when running the binaries yourself:

| Variable | Meaning |
|---|---|
| `APP_ENV` | `development` or `production`. `production` refuses development auth and `sslmode=disable`. |
| `APP_AUTH_MODE` | Only `development` exists (the `X-Customer-ID` header). |
| `HTTP_ADDR` | Listen address, default `:8080`. |
| `LOG_LEVEL` | `debug`, `info`, `warn`, `error`. |
| `DATABASE_URL` | API connection, role `ledger_app`. |
| `DATABASE_MIGRATE_URL` | Migrate connection, role `ledger_migrator`. |
| `DATABASE_READONLY_URL` | Reconcile connection, role `ledger_readonly`. |
| `DB_MAX_CONNS` | Pool size, 1 to 100, default 10. |
| `REQUEST_TIMEOUT` | Per-request limit, 1 s to 60 s. A timeout returns `503`. |

Config errors name the variable and never print its value.

## 12. Migration and code-generation workflow

- **Migrations** live in [`db/migrations`](db/migrations) (goose SQL). They contain no `OWNER TO` or `SET ROLE`:
  `cmd/migrate` connects as `ledger_migrator`, runs `SET ROLE ledger_owner`, applies them, and then audits that every
  object is owned by `ledger_owner`. `docker compose up` runs this for you; to run it by hand:
  `docker compose run --rm migrate up` (also `down`, `status`).
- **Adding a migration:** create `db/migrations/00NN_name.sql` with `-- +goose Up` and `-- +goose Down`. New functions
  and tables need explicit grants in the same migration; the least-privilege tests fail if a grant is missing or too wide.
- **sqlc** generates the typed query layer in `internal/store/db` from the schema and `db/queries` and `db/sqlc_schema.sql`
  (configured in `sqlc.yaml`). Generated code is committed so the build is reproducible. After a schema or query
  change run `sqlc generate`; CI fails if the committed output differs (`make sqlc-check`).

## 13. Testing instructions

Tests use the `-p 1` flag because packages share one database.

**Without a database** (fast; database tests are skipped, not failed):

```sh
go test ./...          # or: make test
make ci                # or: scripts\ci.ps1  (format, vet, staticcheck, govulncheck, race tests, sqlc check, OpenAPI lint)
```

**With the database** (the real suite). Start the stack, then run the tests inside the Compose network so they
connect as the same roles the services use:

```powershell
docker compose up -d --build
scripts\test-db.ps1 -Race -Count 3
```

This runs the schema and least-privilege tests, the HTTP tests, concurrency and idempotency tests, statements and
reversals, reconciliation, and the failure-injection tests. Set `DBTEST_ROUNDTRIP=1` to also run the destructive
migration round-trip test (down to zero and back up), which needs a database you can wipe.

**Stress test** (mixed concurrent workload, then whole-database reconciliation):

```powershell
scripts\stress.ps1 -Duration 300s
```

**Container smoke test** (builds every image, starts a throwaway stack from an empty volume with random passwords,
makes one real request through the running container, replays it, and reconciles; never touches your dev data):

```sh
sh scripts/smoke.sh      # or: make smoke
```

What the suite checks, among other things: balanced journals, no overdraft under concurrent withdrawals,
conservation of money under concurrent transfers, no deadlock reaching a client, replay equality, direct-SQL
attempts to edit or bypass committed history, least-privilege grants per role, error mapping, and that every
registered route and error code appears in the OpenAPI file.

Actual commands, exit codes and results for each phase are recorded in [`docs/verification.md`](docs/verification.md).

## 14. Example API requests

The same requests are in [`docs/examples.http`](docs/examples.http) (VS Code REST Client or JetBrains HTTP Client).
With the stack running (curl, `sh`; use `jq` if you have it). Values in angle brackets are placeholders.

```sh
BASE=http://127.0.0.1:8080

# 1. Create a customer. Copy "id" from the response.
curl -s -X POST $BASE/api/v1/customers \
  -d '{"full_name":"Ada Example","email":"ada@example.test"}'

# 2. Create an account. Copy "account_id".
curl -s -X POST $BASE/api/v1/accounts \
  -H "X-Customer-ID: <customer-id>" -d '{"currency":"NGN"}'

# 3. Deposit NGN 5,000.00 (500000 kobo). Run it twice: the second response has "Idempotent-Replayed: true".
curl -si -X POST $BASE/api/v1/accounts/<account-id>/deposits \
  -H "X-Customer-ID: <customer-id>" -H "Idempotency-Key: example-deposit-0001" \
  -d '{"amount_minor":500000,"currency":"NGN"}'

# 4. Balance.
curl -s $BASE/api/v1/accounts/<account-id>/balance -H "X-Customer-ID: <customer-id>"

# 5. Withdraw more than the balance: 422 INSUFFICIENT_FUNDS.
curl -si -X POST $BASE/api/v1/accounts/<account-id>/withdrawals \
  -H "X-Customer-ID: <customer-id>" -H "Idempotency-Key: example-withdrawal-0001" \
  -d '{"amount_minor":900000000,"currency":"NGN"}'

# 6. Transfer between two of your accounts.
curl -s -X POST $BASE/api/v1/transfers \
  -H "X-Customer-ID: <customer-id>" -H "Idempotency-Key: example-transfer-0001" \
  -d '{"source_account_id":"<account-id>","destination_account_id":"<other-account-id>","amount_minor":200000,"currency":"NGN"}'

# 7. Reverse a transaction (use "transaction_id" from a deposit or transfer response).
curl -s -X POST $BASE/api/v1/transactions/<transaction-id>/reversals \
  -H "X-Customer-ID: <customer-id>" -H "Idempotency-Key: example-reversal-0001" \
  -d '{"reason":"example reversal"}'

# 8. History and statement.
curl -s "$BASE/api/v1/accounts/<account-id>/transactions?limit=20" -H "X-Customer-ID: <customer-id>"
curl -s "$BASE/api/v1/accounts/<account-id>/statement?from=2026-01-01&to=2026-12-31" -H "X-Customer-ID: <customer-id>"
```

On Windows PowerShell, use `curl.exe` (not the `curl` alias) and put the JSON in a file or single-quote it with
escaped inner quotes, or use [`docs/examples.http`](docs/examples.http).

## 15. Known limitations and future improvements

**What this project does not provide.** It is not a real bank and has none of: regulatory or compliance controls
(KYC/AML, reporting, audit certification), settlement or payment-network integration, fraud monitoring, multi-currency
or FX, fees, interest, holds, card processing, disaster recovery, or a production security certification.

**Accepted limitations** (full list: [`docs/architecture.md`](docs/architecture.md) section 17.2):

1. **No real authentication.** `X-Customer-ID` is a development identity: anyone who can reach the API can claim
   any customer. That is why the ports bind to loopback, and why `APP_ENV=production` refuses to start in this mode.
   Authorization at the account boundary is real and tested; the identity feeding it is not.
2. **The application credential is posting authority.** A stolen `ledger_app` credential can post for any customer.
3. **Owner-level tampering is not prevented.** Superusers and the object owner can disable triggers or edit rows.
   Reconciliation can detect inconsistent edits after the fact; it cannot prove a careful edit did not happen. There is
   no hash chain and no external audit shipping.
4. **Account creation can duplicate** after a lost response; idempotency keys never expire.
5. **Statements are as of their first page.** Postings made later appear only in a new statement series.
6. **Reconciliation detects and never repairs.** Its mismatch result is the exit code; it is not exported as a metric.
7. **Single currency, single clearing account, single node.** The stress and smoke results are not a capacity claim.
8. **`/metrics` has no authentication** and is not meant to be public. There is no rate limiting.

**Future improvements:** real authentication (JWT or mTLS) behind the existing identity seam; a separate metrics
listener; rate limiting; a hash-chained journal with external audit shipping; exporting the reconciliation result as a
metric; read-only root filesystem for the migrate container; multi-currency with FX and fees; holds and
authorizations. The security review ([`docs/security-review.md`](docs/security-review.md)) lists each finding with its disposition.

---

## Engineering decisions

The full table is [`docs/architecture.md`](docs/architecture.md) section 16 (D1 to D30). The ones that shape the code most:

| Decision | Why |
|---|---|
| **D1** Integer minor units (`BIGINT`) | Exact, fast, no float or decimal handling in the money path. |
| **D2** Journal is the source of truth; balance is a projection | Balances can always be recomputed and reconciled. |
| **D3/D21** One posting function is the only write path; deferred triggers are the backstop | Locking, funds checks, projection and audit stay in one transaction, and bypasses fail at commit. |
| **D5** READ COMMITTED with ordered row locks, not SERIALIZABLE | Predictable locking and no deadlock cycles, with fewer client-visible retries. |
| **D6/D25/D26** Idempotency inside the database, storing references to immutable rows, fingerprinting in SQL | Applies to every caller and cannot disagree with the payload. |
| **D7** Store business rejections under the key | A retry cannot succeed only because funds later arrived. |
| **D8/D16** Reversal is a new transaction; frozen accounts accept no reversals | History is preserved; a freeze cannot be bypassed. |
| **D10/D23** Keyset pagination on a per-account sequence, bounds carried in the cursor | Stable pages with no open transaction across HTTP calls. |
| **D11** `404` for resources you do not own | Does not reveal which accounts exist. |
| **D12/D20** Development identity behind a seam | Authorization is real and testable; authentication is honestly absent. |
| **D13** `ledger` package has no I/O | Fast unit tests for the accounting rules. |
| **D24/D27** Startup privilege guard; separate owner, migrator, app and read-only roles | Misconfiguration becomes a startup failure; least privilege is checked in tests. |

## Project layout

```
cmd/            api, migrate, reconcile entry points
internal/       config, http, service, ledger, store (sqlc-generated code in store/db), observability, reconcile
db/migrations/  goose migrations 0001 to 0010 (db/queries and db/sqlc_schema.sql feed sqlc)
deploy/postgres first-boot role bootstrap
api/            OpenAPI 3.1 specification
tests/          HTTP, concurrency, statement, reversal, reconciliation, hardening and stress tests
scripts/        PowerShell equivalents of the Makefile targets, plus scripts/smoke.sh
docs/           architecture, plan, security review, verification record, example requests
```

## Continuous integration

[`.github/workflows/ci.yml`](.github/workflows/ci.yml) runs on every push and pull request, and weekly. Two jobs: **`ci`**
(format check, vet, staticcheck, `govulncheck`, race tests against a PostgreSQL service with least-privilege roles,
sqlc reproducibility, OpenAPI lint, reconciliation, migration round trip) and **`smoke`** (the container smoke test).
Actions are pinned by commit SHA. The weekly run exists because `govulncheck` reads a database that changes: a
vulnerability published in the Go standard library can fail a build in which no code changed. Two such failures,
and their fixes, are recorded in [`docs/verification.md`](docs/verification.md).

## Documents

| Document | Contents |
|---|---|
| [`docs/architecture.md`](docs/architecture.md) | The full design: accounting, schema, posting procedure, concurrency, idempotency, security, decisions. |
| [`docs/implementation-plan.md`](docs/implementation-plan.md) | The phase plan and acceptance criteria. |
| [`docs/security-review.md`](docs/security-review.md) | Phase 6 review: findings and dispositions. |
| [`docs/verification.md`](docs/verification.md) | Every quality command run, with exit codes and results, phase by phase. |
| [`docs/examples.http`](docs/examples.http) | Example requests. |
| [`api/openapi.yaml`](api/openapi.yaml) | The API contract. |

There is no `LICENSE` file yet; until one is added, all rights are reserved by default.
