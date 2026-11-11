# Core Banking Ledger Engine: Architecture and Design

Status: **Design revision 4. Nothing in this document is implemented or verified.** A mechanism
described here is a design until the acceptance test named in [implementation-plan.md](implementation-plan.md)
has run and passed.

This is an educational portfolio project. It is not a banking product. It does not provide
regulatory compliance, settlement integration, fraud monitoring, or production security certification.

### Revision history

| Revision | Focus | Status |
|---|---|---|
| 1 | Initial design | Superseded |
| 2 | Posting procedure, idempotency schema, snapshot design, reversal rules, trigger catalogue | Superseded |
| 3 | Identity trust boundary, privileges, parity table | Superseded |
| 4 | Idempotency boundary, role ownership, financial bounds, statement edge cases, plan consistency | Design only |
| 4.1 | Approval rule (explicit response to every item); replay request-ID contract (rule R1, §13) | Clarification only |

### Revision 4 summary

| # | Issue | Change |
|---|---|---|
| 1 | Idempotency was described as database-guaranteed, but `ledger_app` could execute `post_journal` directly, skipping the key | The idempotency state machine moves into one SQL entry point, `submit_money_request`. `post_journal` is not executable by any application role. Ordinary callers cannot move money without a key. The residual bypass is limited to owner and superuser sessions and to the caller-supplied actor (§7.2, §7.5). |
| 2 | Role ownership was asserted, not specified | `ledger_migrator` has no inherited owner rights. Migrations run after `SET ROLE ledger_owner`. Objects are created in a dedicated `ledger` schema owned by `ledger_owner`. Acceptance criteria inspect the catalog (§15.2 to §15.4). |
| 3 | No maximum balance or overflow behavior; clearing account semantics undefined | Balance maximum, entry-count limit, overflow rule, clearing identity, and atomic rejection tests are defined (§9). |
| 4 | Statement edge cases and cursor validation were incomplete | Cursor validation order, ownership checks, and tests for in-flight transfers, rollback after sequence allocation, empty accounts, and empty ranges are specified (§12.6, §12.7). |
| 5 | Plan inconsistencies: Goose CLI vs library, `fmt` vs `fmt-check`, duplicated decisions, stale environment facts | The approval checklist lives only in §17. The plan's baseline and command contract are revised (plan). |
| 6 | Scope and safety | Reaffirmed as educational. Requirements preserved except where noted in the ADRs (§16). |

---

## 1. Scope

In scope:

- Customers and customer accounts. NGN only in the MVP (section 9).
- Deposits, withdrawals, and internal transfers between accounts in the same currency.
- Double-entry journal postings, with immutable posted entries.
- Idempotent money-moving requests, with stored completed and rejected outcomes.
- Compensating reversals.
- Transaction history and account statements with sequence-bounded pagination.
- A read-only reconciliation command.
- Structured logs, metrics, health and readiness endpoints, and request IDs.

Out of scope (documented as limitations):

- Real authentication. A development-only identity header is used (section 8).
- FX, multi-currency transfers, overdrafts, interest, fees, holds, and authorizations.
- Settlement with payment rails, KYC/AML, sanctions screening, and fraud monitoring.
- Tamper-evident hash chaining of the journal, and external audit log shipping.
- Multi-node deployment, sharding, event streaming, and read models.

---

## 2. Architecture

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

### Component responsibilities

| Component | Responsibility | Must not |
|---|---|---|
| `cmd/api` | Wire config, logger, pool, service, HTTP server. Run the privilege guard. Handle shutdown. | Load migrator or read-only DSNs. |
| `internal/config` | Read and validate environment variables. Fail fast. | Log secret values. |
| `internal/http` | Routing, body limits, `Idempotency-Key` presence, shape validation, error and outcome mapping. | Touch SQL or ledger rules. |
| `internal/service` | Use cases. Ownership pre-check. Calls `submit_money_request` once per attempt. Retries on deadlock or serialization failure. | Decide financial outcomes. |
| `internal/ledger` | Pure rules: money type, currency whitelist, bounds, account state machine, transition table, error-code table. No I/O. | Import pgx or net/http. |
| `internal/store` | pgx pool and session settings, SQLSTATE classification, sqlc-generated calls. | Make business decisions. |
| `db/migrations` | Schema, triggers, functions, grants. Applied only by `cmd/migrate`. | Contain `OWNER TO` or `SET ROLE` statements. |
| `cmd/migrate` | Connect as migrator, `SET ROLE ledger_owner`, run goose library migrations, audit ownership. | Run inside the API process. |
| `cmd/reconcile` | Read-only drift report. | Write any row. |

Dependencies point one way: `http → service → (ledger, store)`. `ledger` imports nothing from the project.

**Where rules live.** The Go `ledger` package validates request shape and decides what may be requested.
The database re-checks every rule that protects financial state (idempotency, status, currency, funds,
balance bounds, authorization of the supplied actor) under locks. Decision D14 records the trade-off.

---

## 3. Accounting model

### 3.1 Concepts

| Concept | Table | Meaning |
|---|---|---|
| Customer | `customers` | A person or organization that owns accounts. |
| Currency | `currencies` | Supported ISO 4217 codes and minor exponents. NGN only in the MVP. |
| Customer account | `accounts` | Public account number, currency, status, and balance projection. |
| Ledger account | `ledger_accounts` | Accounting bucket. Each customer account has one customer-owned ledger account of type `LIABILITY`. One system account, `NGN-SETTLEMENT-CLEARING` (type `ASSET`), is seeded. |
| Journal transaction | `journal_transactions` | One financial event: deposit, withdrawal, transfer, or reversal. Immutable after posting. |
| Journal entry | `journal_entries` | One debit or credit within exactly one journal transaction. Immutable after posting. |
| Idempotency record | `idempotency_keys` | Binds `(customer_id, Idempotency-Key)` to a fingerprint and an outcome that refers to immutable rows. |
| Audit event | `audit_events` | Append-only record of each posting or status change. |

### 3.2 Debit and credit convention

- Each entry has `direction` (`DEBIT` or `CREDIT`) and a positive `amount_minor`. Signs are not stored.
- Each journal transaction satisfies **sum(DEBIT) = sum(CREDIT)**, with 2 to 10 entries, all in the transaction's currency.

### 3.3 Normal balances

| Ledger type | Normal balance | Increases with | Example |
|---|---|---|---|
| `ASSET` | Debit | Debit | `NGN-SETTLEMENT-CLEARING` |
| `LIABILITY` | Credit | Credit | Each customer account |
| `EQUITY`, `REVENUE` | Credit | Credit | Declared; no postings in the MVP |
| `EXPENSE` | Debit | Debit | Declared; no postings in the MVP |

A customer account's ledger balance is `SUM(CREDIT) - SUM(DEBIT)` over its ledger account.

### 3.4 Posting templates

| Operation | Debit | Credit |
|---|---|---|
| Deposit ₦5,000 into A | Settlement clearing 500,000 | A liability 500,000 |
| Withdrawal ₦2,000 from A | A liability 200,000 | Settlement clearing 200,000 |
| Transfer ₦5,000, A to B | A liability 500,000 | B liability 500,000 |
| Reversal of a deposit | A liability (original amount) | Settlement clearing (original amount) |
| Reversal of a withdrawal | Settlement clearing (original amount) | A liability (original amount) |
| Reversal of a transfer | B liability (original amount) | A liability (original amount) |

A reversal is a new posting with swapped directions. It never edits an original row.

### 3.5 Pending and posted

There is no pending state. A journal transaction and its entries are written by one call to the posting
procedure, in one database transaction. Either it commits, or no journal rows exist. Holds and
authorizations are out of scope. A future hold model would need its own table.

A transaction's status is derived, not stored: `POSTED` if it exists, `REVERSED` if a reversal row references it.

### 3.6 Journal, projection, and statements

```
journal_entries (source of truth)
   ├─► statements and history (balance_after_minor on each customer entry)
   ├─► reconciliation (sums, balance_after chain, clearing identity)
   └─ written in the same transaction by the posting procedure ─► accounts.balance_minor (projection)
```

- The journal is the source of truth. Balances can be recomputed from it.
- `accounts.balance_minor` is a projection, written only by the posting procedure in the same transaction as its entries.
- `journal_entries.balance_after_minor` is the account's balance immediately after that entry, computed under the account lock.
- Statements read posted entries only. They never read the projection.

### 3.7 Settlement clearing account

`NGN-SETTLEMENT-CLEARING` is the single system ledger account in the MVP. Its intended meaning and
allowed behavior are defined in section 9.4.

---

## 4. Database schema

All monetary columns are `BIGINT` in minor units. Timestamps are `TIMESTAMPTZ`. Internal IDs are UUIDs
from `gen_random_uuid()`. All objects live in schema `ledger` (section 15.2).

```mermaid
erDiagram
    currencies ||--o{ ledger_accounts : denominates
    currencies ||--o{ accounts : denominates
    currencies ||--o{ journal_transactions : denominates
    customers ||--o{ accounts : owns
    ledger_accounts ||--o| accounts : "customer ledger (1:1)"
    accounts |o--o{ journal_entries : "customer entries"
    ledger_accounts ||--o{ journal_entries : posts
    journal_transactions ||--|{ journal_entries : "contains (2 to 10)"
    journal_transactions |o--o| journal_transactions : reversal_of
    customers ||--o{ idempotency_keys : scopes
    idempotency_keys }o--o| journal_transactions : "COMPLETED refers to"
```

### 4.1 Tables

Constants used in constraints (single source; also in `internal/ledger`):

| Constant | Value | Meaning |
|---|---|---|
| `AMOUNT_MAX` | `1000000000000` | Largest single entry: ₦10,000,000,000.00 |
| `BALANCE_MAX` | `10000000000000` | Largest account balance: ₦100,000,000,000.00 |
| `ENTRIES_MAX` | `10` | Entries per journal transaction |

**`currencies`**: `code CHAR(3) PK CHECK (code ~ '^[A-Z]{3}$')`, `minor_exponent SMALLINT CHECK (minor_exponent BETWEEN 0 AND 4)`, `is_enabled BOOLEAN`. Seeded with `NGN`, exponent 2.

**`customers`**: `id UUID PK`, `full_name TEXT CHECK (length(full_name) BETWEEN 1 AND 200)`,
`email TEXT NOT NULL UNIQUE CHECK (email = lower(email))`, `created_at`. No national IDs or dates of birth.
No update path is granted.

**`ledger_accounts`**: `id UUID PK`, `code TEXT UNIQUE`,
`type CHECK (type IN ('ASSET','LIABILITY','EQUITY','REVENUE','EXPENSE'))`,
`normal_balance CHECK (normal_balance IN ('DEBIT','CREDIT'))`,
`currency CHAR(3) REFERENCES currencies(code)`, `customer_owned BOOLEAN`, `is_settlement_clearing BOOLEAN NOT NULL DEFAULT false`, `created_at`.
- `CHECK ((type IN ('ASSET','EXPENSE')) = (normal_balance = 'DEBIT'))`.
- `CHECK (NOT customer_owned OR type = 'LIABILITY')`.
- `CHECK (NOT (customer_owned AND is_settlement_clearing))`.
- Partial unique index `(currency) WHERE is_settlement_clearing`: at most one clearing account per currency.
- `UNIQUE (id, currency)` supports composite foreign keys.
- Immutable after creation (TRG-3).

**`accounts`**: `id UUID PK`, `customer_id UUID REFERENCES customers(id)`,
`account_number CHAR(10) UNIQUE CHECK (account_number ~ '^[0-9]{10}$')`,
`currency CHAR(3) REFERENCES currencies(code)`,
`status CHECK (status IN ('ACTIVE','FROZEN','CLOSED'))`,
`ledger_account_id UUID NOT NULL UNIQUE`,
`balance_minor BIGINT NOT NULL DEFAULT 0 CHECK (balance_minor BETWEEN 0 AND 10000000000000)`,
`last_posted_at TIMESTAMPTZ NULL`, `created_at`, `closed_at TIMESTAMPTZ NULL`.
- `FOREIGN KEY (ledger_account_id, currency) REFERENCES ledger_accounts(id, currency)`.
- `CHECK (status <> 'CLOSED' OR balance_minor = 0)`.
- `CHECK (balance_minor = 0 OR last_posted_at IS NOT NULL)`.
- Written only by `create_account`, `submit_money_request` (through `post_journal`), and `change_account_status`.

**`journal_transactions`**: `id UUID PK`, `reference TEXT UNIQUE` (generated in SQL from the sequence `transaction_reference_seq`, for example `TXN-2026-0000000123`, at least 10 digits; migration 0010 replaced the original 8 random hex characters, which collide near 100,000 transactions),
`kind CHECK (kind IN ('DEPOSIT','WITHDRAWAL','TRANSFER','REVERSAL'))`,
`currency CHAR(3) REFERENCES currencies(code)`,
`description TEXT CHECK (length(description) <= 280)`,
`reversal_of_id UUID NULL REFERENCES journal_transactions(id)`,
`reversal_reason TEXT CHECK (length(reversal_reason) BETWEEN 1 AND 280)`,
`initiated_by_customer_id UUID NULL REFERENCES customers(id)`, `request_id TEXT NULL`,
`posted_at TIMESTAMPTZ NOT NULL`.
- `CHECK ((kind = 'REVERSAL') = (reversal_of_id IS NOT NULL))`.
- `CHECK ((kind = 'REVERSAL') = (reversal_reason IS NOT NULL))`.
- `CHECK (reversal_of_id IS NULL OR reversal_of_id <> id)`.
- Partial unique index `(reversal_of_id) WHERE reversal_of_id IS NOT NULL`: one reversal per original.
- Immutable (TRG-3).

**`journal_entries`**: `id UUID PK`, `seq BIGINT GENERATED ALWAYS AS IDENTITY UNIQUE` (default cache, section 6.3),
`journal_transaction_id UUID REFERENCES journal_transactions(id)`,
`ledger_account_id UUID NOT NULL`, `account_id UUID NULL REFERENCES accounts(id)`,
`currency CHAR(3) NOT NULL`,
`direction CHECK (direction IN ('DEBIT','CREDIT'))`,
`amount_minor BIGINT NOT NULL CHECK (amount_minor BETWEEN 1 AND 1000000000000)`,
`balance_after_minor BIGINT NULL CHECK (balance_after_minor BETWEEN 0 AND 10000000000000)`,
`posted_at TIMESTAMPTZ NOT NULL`.
- `FOREIGN KEY (ledger_account_id, currency) REFERENCES ledger_accounts(id, currency)`.
- `CHECK ((account_id IS NULL) = (balance_after_minor IS NULL))`.
- Indexes: `(account_id, seq)` for statements; `(journal_transaction_id)` for balance checks.
- Immutable (TRG-3, TRG-4).

**`idempotency_keys`**: `id UUID PK`, `customer_id UUID REFERENCES customers(id)`,
`idempotency_key TEXT CHECK (idempotency_key ~ '^[!-~]{1,255}$')`,
`operation CHECK (operation IN ('DEPOSIT','WITHDRAWAL','TRANSFER','REVERSAL'))`,
`request_fingerprint CHAR(64) NOT NULL` (SHA-256 hex, computed in SQL, section 7.3),
`outcome CHECK (outcome IN ('COMPLETED','REJECTED'))`,
`journal_transaction_id UUID NULL REFERENCES journal_transactions(id)`,
`error_code TEXT NULL`, `created_at TIMESTAMPTZ`.
- `UNIQUE (customer_id, idempotency_key)`.
- `CHECK ((outcome = 'COMPLETED') = (journal_transaction_id IS NOT NULL))`.
- `CHECK ((outcome = 'REJECTED') = (error_code IS NOT NULL))`.
- There are **no stored response bodies** (decision D25). Replays are rebuilt from the referenced immutable rows.
- Immutable (TRG-3, TRG-4). Direct INSERT is revoked from `ledger_app`.

**`audit_events`**: `id UUID PK`, `seq BIGINT GENERATED ALWAYS AS IDENTITY UNIQUE`, `occurred_at TIMESTAMPTZ`,
`event_type TEXT` (`POSTED`, `ACCOUNT_CREATED`, `STATUS_CHANGED`), `actor_customer_id UUID NULL`,
`journal_transaction_id UUID NULL`, `account_ids UUID[]`, `currency CHAR(3) NULL`,
`amount_minor BIGINT NULL CHECK (amount_minor BETWEEN 1 AND 1000000000000)`,
`request_id TEXT NULL`, `details JSONB` (no secrets, no personal data).
- Insert-only, written by posting functions in the same transaction as the event.

### 4.2 Rationale

- **One ledger account per customer account.** Statements and reconciliation read directly from entries.
- **Stored projection with CHECK bounds.** The no-overdraft and balance-maximum rules hold even if application code fails, and the projection is written only by posting.
- **`balance_after_minor` per customer entry.** Constant-cost statement pages. Written once, under the lock.
- **No stored response bodies.** A stored body would be a caller-supplied blob. Rebuilding from immutable rows makes replays exact and keeps the database as the authority (D25).
- **Dedicated `ledger` schema.** No object shares a schema with other tenants or extensions, so ownership and search path are controlled (section 15.2).

---

## 5. Posting procedure and database invariants

### 5.1 Database functions

Two layers. Only the public layer is executable by `ledger_app`.

| Function | Layer | Executable by `ledger_app` | Purpose |
|---|---|---|---|
| `create_account(...)` | Public | Yes | Creates a ledger account and an account with zero balance. Not money-moving. |
| `submit_money_request(...)` | Public | Yes | The only money-moving entry point. Implements idempotency (section 7), then calls `post_journal`. |
| `change_account_status(...)` | Public | Yes | Validates and applies a status transition. Not money-moving. |
| `post_journal(...)` | Internal | **No** | Posts one balanced journal transaction under locks. Called only by `submit_money_request`. |
| `build_reversal_entries(...)` | Internal | **No** | Locks the original transaction header and builds mirrored entries. |
| `assert_balanced(...)`, trigger functions | Internal | **No** | Invoked by triggers. |

All functions are owned by `ledger_owner`, use `SET search_path = ledger, pg_catalog`, and are
`SECURITY DEFINER` where they touch tables the caller may not write. `EXECUTE` is revoked from `PUBLIC`.
Internal functions have no `EXECUTE` grant for application roles.

### 5.2 Posting sequence

**`submit_money_request`** (section 7.3 gives the full flow). Summary:

1. Input validation that does not depend on ledger state. Failures are **not stored**: key syntax,
   kind, currency whitelist, entry count 2 to 10 (`LG031`), amounts 1 to `AMOUNT_MAX` (`LG032`),
   directions, and at most one entry per account in the request.
2. Advisory lock on `(customer, key)`.
3. Fingerprint computed in SQL over the financial inputs.
4. Existing key row: compare fingerprint and return the stored outcome, or `KEY_REUSED`.
5. Otherwise, in a sub-block: `build_reversal_entries` for REVERSAL, then `post_journal`, then store
   `COMPLETED`. Business rejections are caught, and `REJECTED` is stored.

**`post_journal`** (internal):

1. Lock each customer account in ascending `id`, one `SELECT ... FOR UPDATE` per account.
2. For each account:
   - Status is `ACTIVE` (`LG010`).
   - Currency equals the transaction currency (`LG011`).
   - **Authorization against the supplied actor** (`LG015`; a NULL actor fails closed). WITHDRAWAL and
     TRANSFER require the actor to own the debited account. DEPOSIT requires the actor to own the
     credited account. REVERSAL requires the actor to own at least one touched account.
3. Bounds (section 9): `candidate = balance_minor + delta`. If `candidate < 0`, raise `LG012`. If
   `candidate > BALANCE_MAX`, raise `LG030`.
4. `v_posted := greatest(clock_timestamp(), max(last_posted_at) + interval '1 microsecond')` over the locked accounts.
5. `set_config('ledger.posting_id', journal_id::text, true)`.
6. Insert header, then entries with `balance_after_minor`.
7. Update each customer account's `balance_minor` and `last_posted_at`.
8. Insert the audit event.
9. Return `v_posted`. COMMIT then runs the deferred balance checks (TRG-7, TRG-8).

**`build_reversal_entries`** locks the original header with `SELECT ... FOR UPDATE`. It raises
`LG017` if the original does not exist, `LG016` if its kind is not reversible, and `LG013` if a
reversal already exists. It returns the mirrored entries. Lock order: idempotency advisory lock,
then the original header, then customer accounts ascending. Section 6.1 gives the proof.

A sketch of the core of `post_journal`. Illustrative only; the migration is written in Phase 3.

```sql
CREATE FUNCTION ledger.post_journal(
    p_journal_id uuid, p_reference text, p_kind text, p_currency char(3), p_description text,
    p_actor uuid, p_request_id text, p_reversal_of uuid, p_reversal_reason text, p_entries jsonb
) RETURNS timestamptz
LANGUAGE plpgsql SECURITY DEFINER SET search_path = ledger, pg_catalog AS $$
DECLARE
    r        record;
    v_posted timestamptz;
BEGIN
    -- 1. lock customer accounts one at a time, ascending id
    FOR r IN SELECT DISTINCT (e->>'account_id')::uuid AS id
               FROM jsonb_array_elements(p_entries) AS e
              WHERE e->>'account_id' IS NOT NULL
              ORDER BY 1
    LOOP
        PERFORM 1 FROM accounts WHERE id = r.id FOR UPDATE;
    END LOOP;

    -- 2-3. status, currency, authorization, and bounds checks under the locks (omitted)

    -- 4. strictly monotonic posting time
    SELECT greatest(clock_timestamp(),
                    coalesce(max(a.last_posted_at), '-infinity') + interval '1 microsecond')
      INTO v_posted
      FROM accounts a
     WHERE a.id IN (SELECT (e->>'account_id')::uuid FROM jsonb_array_elements(p_entries) e
                     WHERE e->>'account_id' IS NOT NULL);

    -- 5-8. marker, header, entries, projections, audit (omitted)
    PERFORM set_config('ledger.posting_id', p_journal_id::text, true);

    RETURN v_posted;
END $$;
```

### 5.3 Triggers: timing and behavior

Every trigger is `ENABLE ALWAYS`, so it also fires under `session_replication_role = replica`. All
trigger functions pin `search_path`.

- **BEFORE ROW** runs before the row is written. Raising an exception aborts the statement.
- **AFTER ROW DEFERRABLE INITIALLY DEFERRED** queues an event on write and runs it at **COMMIT**, after
  every statement. A ROLLBACK drops queued events. A rolled-back savepoint drops its events.

| ID | Table | Timing | Check | On violation | On ROLLBACK | Direct SQL, autocommit |
|---|---|---|---|---|---|---|
| TRG-1 | `journal_transactions` | BEFORE INSERT | Posting marker equals `NEW.id` (`LG002`) | Statement fails | Nothing written | Fails immediately |
| TRG-2 | `journal_entries` | BEFORE INSERT | (a) Marker equals `NEW.journal_transaction_id` (`LG002`). (b) Customer-owned ledger ⇒ `account_id` set and its `ledger_account_id` matches. System ledger ⇒ must be the settlement clearing account and `account_id` NULL (`LG014`). (c) Entry currency equals header currency (`LG011`). | Statement fails | Nothing written | Fails immediately |
| TRG-3 | `journal_entries`, `journal_transactions`, `audit_events`, `idempotency_keys`, `ledger_accounts` | BEFORE UPDATE OR DELETE | Always raises (`LG001`) | Statement fails | Nothing written | Fails immediately |
| TRG-4 | Same tables | BEFORE TRUNCATE, statement | Always raises (`LG001`) | Statement fails | Nothing written | Fails immediately |
| TRG-5 | `accounts` | BEFORE UPDATE | If `balance_minor` or `last_posted_at` changes, marker must be set (`LG003`) | Statement fails | Nothing written | Fails immediately |
| TRG-6 | `accounts` | BEFORE DELETE | Always raises (`LG001`) | Statement fails | Nothing written | Fails immediately |
| TRG-7 | `journal_transactions` | AFTER INSERT, DEFERRED | `assert_balanced(NEW.id)` (below) (`LG020`) | **COMMIT fails**; whole transaction rolled back | Event dropped | A header with no entries fails at its own commit |
| TRG-8 | `journal_entries` | AFTER INSERT, DEFERRED | `assert_balanced(NEW.journal_transaction_id)` | As TRG-7 | As TRG-7 | A lone entry fails at its own commit |

`assert_balanced(j)` requires: between 2 and `ENTRIES_MAX` entries; `SUM(DEBIT) = SUM(CREDIT)`
computed as `numeric`; one currency equal to the header's; and at most one customer entry per account.

Behavior details:

- **Why the balance check is deferred.** Entries are inserted row by row. An immediate check would see a partial transaction. The deferred check sees the final state once, at COMMIT.
- **Trigger security.** The deferred checks run at COMMIT, after `post_journal` has returned, so they run as the
  session user (`ledger_app` for the API). Both are `SECURITY DEFINER` so they can call `assert_balanced`, which
  only `ledger_owner` may execute. Found by the Phase 3 test run: without this, every money-moving call failed
  with `42501`.
- **`SET CONSTRAINTS ALL IMMEDIATE`** moves the check to the end of each statement. It does not weaken it.
- **Savepoints.** Business rejections are raised before any row is written, so no deferred event exists when a sub-block rolls back. A deferred failure cannot be caught by a savepoint, because it fires at the outer COMMIT.
- **`submit_money_request` as one statement.** Called in autocommit, the whole function is one transaction. Its deferred checks run at its COMMIT, and a failure there leaves nothing stored.

### 5.4 Invariant enforcement summary

| Invariant | Enforcement | Notes |
|---|---|---|
| Entry amount in `[1, AMOUNT_MAX]` | `CHECK`; input validation before the key lookup; `LG032` | Section 9.1 |
| Account balance in `[0, BALANCE_MAX]` | `CHECK`; `LG030` and `LG012` under lock | Section 9.2 |
| Balanced, 2 to 10 entries, one currency, one entry per account | TRG-7, TRG-8 at COMMIT; input validation | Database-enforced |
| Currency consistency | Composite FKs; TRG-2(c) | |
| Only clearing as system ledger | TRG-2(b) | Section 9.4 |
| Entries and headers written only by a posting | Privileges; TRG-1 and TRG-2 marker | Owner limit: section 5.5 |
| Posted rows immutable | TRG-3, TRG-4, privileges | |
| At most one reversal per original | Partial unique index; `LG013` | |
| Balance changes only through posting | TRG-5; privileges | |
| At most one committed COMPLETED per (actor, key) | Advisory lock; unique index; function flow (§7.2) | Owner limit: §7.5 |
| Projection equals journal | **Not a constraint.** Written in one transaction by the posting function. Detected by `cmd/reconcile`. | Section 6.5 |
| Balance chain (`balance_after` steps) | Computed by the posting function; verified by reconciliation | |
| Clearing identity (clearing net debit = Σ customer balances) | **Not a constraint.** Holds by construction (§9.4); verified by reconciliation and concurrency tests | |

### 5.5 Direct SQL attempts against committed history

| Attempt | Role | Rejected by | Result |
|---|---|---|---|
| INSERT entry into a committed transaction | `ledger_app` | No INSERT privilege | `42501` |
| UPDATE or DELETE on ledger or audit tables | `ledger_app` | No privilege | `42501` |
| Call `post_journal` directly | `ledger_app` | No EXECUTE | `42501` |
| Call `build_reversal_entries` directly | `ledger_app` | No EXECUTE | `42501` |
| INSERT into `idempotency_keys` | `ledger_app` | No INSERT privilege | `42501` |
| UPDATE or DELETE a committed row | Owner | TRG-3 | `LG001` |
| TRUNCATE a ledger table | Owner | TRG-4 | `LG001` |
| INSERT entry into a committed transaction, no marker | Owner | TRG-2(a) | `LG002` |
| Same, after setting the marker by hand | Owner | **Not blocked by a trigger.** A balanced pair passes the deferred check. | Succeeds |
| UPDATE `accounts.balance_minor` | Owner | TRG-5 | `LG003` |
| Same, after `ALTER TABLE ... DISABLE TRIGGER` | Owner | Nothing in the database | Succeeds; reconciliation detects it |

**Trust limitation.** Owners, migrators, and superusers can disable triggers, set the posting marker,
replace functions, or edit data. The database cannot stop this from inside. The controls are:

1. No application connection has ownership, superuser, `CREATEROLE`, `CREATEDB`, or `BYPASSRLS` (section 15.4).
2. Reconciliation (section 6.5) recomputes balances, the `balance_after` chain, and the clearing identity, using a read-only role.
3. Ownership-level actions (DDL, role changes, trigger changes) are logged outside the database. This is an operations control.
4. Future: hash-chained journal (section 17, item 12).

### 5.6 Error codes

Raised with custom SQLSTATE values, so Go maps them without matching message text.

| SQLSTATE | Meaning | Stored as REJECTED? | API result |
|---|---|---|---|
| `LG001` | Change or truncate of posted history | No | 500 `INTERNAL`, alert |
| `LG002` | Entry or header written outside a posting | No | 500 `INTERNAL`, alert |
| `LG003` | Projection changed outside a posting | No | 500 `INTERNAL`, alert |
| `LG010` | Account not `ACTIVE` | Yes | 422 `ACCOUNT_NOT_ACTIVE` |
| `LG011` | Currency mismatch | Yes | 422 `CURRENCY_MISMATCH` |
| `LG012` | Insufficient funds | Yes | 422 `INSUFFICIENT_FUNDS` |
| `LG013` | Original already reversed | Yes | 409 `ALREADY_REVERSED` |
| `LG014` | Ledger mapping violation (for example, non-clearing system account) | Yes | 422 `INVALID_POSTING` |
| `LG015` | Actor not authorized for the accounts, or actor NULL | Yes | 404 `NOT_FOUND` |
| `LG016` | Kind not reversible | Yes | 409 `NOT_REVERSIBLE` |
| `LG017` | Original transaction not found | Yes | 404 `NOT_FOUND` |
| `LG020` | Deferred balance check failed at COMMIT | No | 500 `INTERNAL`, alert |
| `LG030` | Balance would exceed `BALANCE_MAX` | Yes | 422 `BALANCE_LIMIT_EXCEEDED` |
| `LG031` | Entry count outside 2 to `ENTRIES_MAX` | No | 422 `INVALID_POSTING` |
| `LG032` | Entry amount outside `[1, AMOUNT_MAX]` | No | 422 `INVALID_AMOUNT` |
| `LG033` | Malformed or invalid idempotency key | No | 400 `INVALID_IDEMPOTENCY_KEY` |
| `LG018` | Invalid status transition (change_account_status) | No | 409 `INVALID_TRANSITION` |
| `LG019` | Account balance not zero when closing | No | 409 `ACCOUNT_NOT_EMPTY` |

Phase 3 note: `LG014` is raised in two places. Input checks in `submit_money_request` (unbalanced entries,
duplicate account, unknown currency, unknown kind) happen before the key lookup, so they are **not** stored.
Ledger-mapping failures inside `post_journal` (for example, a system entry on a non-clearing account) are
stored as `REJECTED`. The API maps both to 422 `INVALID_POSTING`.

`KEY_REUSED` is a returned status, not an exception, and is never stored.

---

## 6. Transaction boundaries and concurrency

### 6.1 Strategy

- **Isolation: READ COMMITTED** (default), with explicit row locks and checks inside the functions. SERIALIZABLE was rejected: it would turn most conflicts into retries without adding safety that explicit locks do not provide.
- **One money-moving request = one database transaction = one `submit_money_request` call.** The Go service does not open or manage a transaction for it.
- **Lock order** inside the call: idempotency advisory lock; then, for reversals, the original header row; then customer accounts in ascending `id`. Every path follows this order, so no two calls wait on each other in a cycle. Creation and status functions take only an account row lock, and status changes take no other lock.
- **Session settings** set on every connection in the pool (pgx `AfterConnect`, not once per pool): `lock_timeout = '3s'`, `statement_timeout = '5s'`, `idle_in_transaction_session_timeout = '10s'`.

### 6.2 Per-operation lock plan

| Operation | Locks, in order | Bounds and funds check | Writes |
|---|---|---|---|
| Deposit | Advisory; `accounts[A]` | Balance under `BALANCE_MAX` | Header, 2 entries, projection, audit, key |
| Withdrawal | Advisory; `accounts[A]` | `balance + delta >= 0` and `<= BALANCE_MAX` | As deposit |
| Transfer | Advisory; `accounts[min(A,B)]`, `accounts[max(A,B)]` | Source funds; destination `<= BALANCE_MAX` | As deposit, two projections |
| Reversal | Advisory; original header; affected accounts ascending | Each affected account, as for its direction | As transfer or deposit, plus `reversal_of_id` |
| Status change | `accounts[A]` | Transition table; zero balance for CLOSED | Status, audit |
| Statement and history | None | N/A | None |

### 6.3 Ordering of `seq` and commit

**Claim.** For each account, `journal_entries.seq` order equals the order in which that account's postings commit.

**Argument.** Every entry for account A is inserted inside `post_journal`, after A's row lock is taken and
before the lock is released at COMMIT or ROLLBACK. Two postings touching A cannot overlap. The identity
sequence hands out values in call order. So a later posting on A gets larger `seq` values than an earlier one
on A, and its commit comes later. Within one account, `seq` order equals commit order. An uncommitted
posting on A is later in lock order than every committed one, so its `seq` values are larger than every
committed entry on A (section 12.3).

**Posting paths checked against the claim.**

| Path | Writes entries for A? | A's lock taken before the insert? |
|---|---|---|
| Deposit, withdrawal, transfer (either side), reversal | Yes | Yes, in `post_journal` |
| Account creation, status change | No | Not applicable |
| Direct INSERT by `ledger_app` | Not possible (no privilege) | Not applicable |
| Direct INSERT by owner | Only with TRG-2 bypass (section 5.5) | Not applicable |

**Conditions the claim depends on.**

1. **Identity cache is 1.** A larger cache would let sessions allocate blocks out of call order. Migrations do not set `CACHE`, and a Phase 3 test asserts `cache_size = 1` for each sequence.
2. **Every entry insert is under the lock.** Enforced by `post_journal` and TRG-2.

### 6.4 Deadlocks and serialization failures

- Lock order is fixed, so posting-versus-posting deadlocks should not occur. A deadlock can still occur through a path outside that order, so the service retries.
- On SQLSTATE `40P01` or `40001`, the service calls `submit_money_request` again with the same key, up to 3 attempts, with jittered backoff. This is safe because a failed attempt stored nothing (section 7.4).
- After the budget is exhausted: `503 CONTENTION` with `Retry-After`.
- Retries are logged at WARN with the attempt number, and counted by SQLSTATE.

### 6.5 Projection synchronization: permitted writes

| Table | Column | Who may write | How |
|---|---|---|---|
| `accounts` | `balance_minor`, `last_posted_at` | `post_journal` only | With the posting marker (TRG-5) |
| `accounts` | `status`, `closed_at` | `change_account_status` only | Validated transition; audit |
| `accounts` | Other columns; DELETE | No one | Not granted; TRG-6 |
| Journal headers and entries | Any after posting | No one | TRG-3, no privilege |
| `ledger_accounts` | Any after creation | No one | TRG-3 |
| `audit_events`, `idempotency_keys` | Any | No one | TRG-3; insert only by functions |
| `customers` | Any | No one in the MVP | No update path granted |

**Reconciliation (`cmd/reconcile`, role `ledger_readonly`).** It checks:

1. For each customer account, `SUM(CREDIT) - SUM(DEBIT)` over its ledger account equals `accounts.balance_minor`.
2. The last customer entry's `balance_after_minor` equals `accounts.balance_minor`.
3. Each customer entry's `balance_after_minor` equals the previous one plus its signed amount, starting from 0 (chain check).
4. `accounts.last_posted_at` equals the latest entry's `posted_at`.
5. Globally, total debits equal total credits.
6. Every journal transaction has 2 to 10 entries and balances.
7. Clearing identity: the clearing account's net debit equals the sum of all customer balances (section 9.4).

All sums use `numeric`. Each discrepancy is one JSON line with the object, expected and observed values,
and delta. Exit codes: 0 clean, 2 discrepancies, 1 execution error. It never writes. Correcting a
discrepancy is out of scope, because a silent repair would rewrite history.

---

## 7. Idempotency

### 7.1 Scope

- **Money-moving routes only**: deposits, withdrawals, transfers, reversals. A retry on these could move money twice.
- **Customer creation** is not idempotent. Email is unique, so a retry returns `409 EMAIL_EXISTS`.
- **Account creation** is not idempotent. A retry after a lost response can create a second zero-balance account. Accepted as a limitation (section 17).
- **Status change** is idempotent by definition. Requesting the current status returns `200` and writes no audit event.
- **Scope key**: `(customer_id, Idempotency-Key)`. The customer is the actor supplied to `submit_money_request`.

### 7.2 Database-enforced guarantees, service-workflow guarantees, and limits

**Enforced by the database, for any caller that can execute `submit_money_request`** (including direct SQL with `ledger_app` credentials):

| ID | Guarantee | Mechanism |
|---|---|---|
| G1 | At most one committed `COMPLETED` outcome per `(actor, key)` | Advisory lock inside the function; unique index as backstop |
| G2 | Journal rows and the key row commit or roll back together | Same transaction |
| G3 | The same key with different financial inputs is refused with no writes | Fingerprint computed in SQL over financial inputs (§7.3) |
| G4 | A business rejection is stored atomically; later retries with the same inputs replay it | Sub-block exception handler stores `REJECTED` |
| G5 | Nothing is stored for input validation failures or unexpected failures | Validation precedes the key row; unexpected errors abort the statement |
| G6 | An application role cannot move money without a key | `post_journal` and `build_reversal_entries` are not executable by `ledger_app`; `submit_money_request` requires a valid key |

**Service-workflow guarantees (not enforced by the database):**

| ID | Guarantee | Where |
|---|---|---|
| S1 | HTTP money-moving routes require the `Idempotency-Key` header and pass it through unchanged | `internal/http` |
| S2 | Deadlock and serialization retries reuse the same key | `internal/service` |
| S3 | Outcomes map to HTTP status and replay bodies are rebuilt from immutable rows | `internal/http`, `internal/store` |
| S4 | Ownership is checked before the call, so non-owners get `404` without a call | `internal/service` |

**Limits (stated, not hidden):**

| ID | Limit | Why it is accepted |
|---|---|---|
| L1 | The actor and key scope are caller-supplied. A caller with `ledger_app` credentials can use any actor's key namespace. | Identity limitation (section 8.4). Idempotency holds per supplied actor. |
| L2 | The fingerprint covers financial inputs only. HTTP metadata such as request ID is excluded by design. | Replays of the same financial request must match. |
| L3 | Owner, migrator, and superuser sessions can call `post_journal` directly, skipping keys. | These are not application callers (section 5.5). |
| L4 | Keys never expire in the MVP. | Decision 8 in section 17. |

### 7.3 Flow inside `submit_money_request`

Inputs: `p_actor`, `p_idempotency_key`, `p_request_id`, `p_kind`, `p_currency`, `p_description`,
`p_reversal_of`, `p_reversal_reason`, `p_entries` (jsonb, canonical order: debit before credit,
then account ID order).

1. **Input validation, not stored.** Key matches `^[!-~]{1,255}$` (`LG033`). Kind in the four values. Currency in `currencies` and enabled. For non-reversals: entry count `2..ENTRIES_MAX` (`LG031`), amounts `1..AMOUNT_MAX` (`LG032`), each account at most once. For reversals: `p_entries` is NULL and `p_reversal_of` and reason are present. Any failure raises here and stores nothing.
2. **Advisory lock:** `pg_advisory_xact_lock(hashtextextended(p_actor::text || ':' || p_idempotency_key, 0))`.
3. **Fingerprint:** `encode(sha256(convert_to(concat_ws(E'\x1f', p_kind, p_currency, coalesce(p_description,''), coalesce(p_reversal_of::text,''), coalesce(p_reversal_reason,''), coalesce(p_entries::text,'')), 'UTF8')), 'hex')`.
4. **Existing row** for `(p_actor, p_idempotency_key)`:
   - Fingerprint differs: return `KEY_REUSED`. Store nothing.
   - Fingerprint matches, `COMPLETED`: return `COMPLETED` with `replayed = true` and the journal ID.
   - Fingerprint matches, `REJECTED`: return `REJECTED` with `replayed = true` and the error code.
5. **New request**, in a sub-block:
   - For REVERSAL, call `build_reversal_entries`.
   - Call `post_journal` with a generated journal ID and reference.
   - Insert the key row as `COMPLETED` with the journal ID.
   - Return `COMPLETED` with `replayed = false`.
   - `EXCEPTION WHEN SQLSTATE 'LG010' OR 'LG011' OR 'LG012' OR 'LG013' OR 'LG014' OR 'LG015' OR 'LG016' OR 'LG017' OR 'LG030'`: store the key row as `REJECTED` with the SQLSTATE as `error_code`. Return `REJECTED`.
   - Any other error (including `LG001`–`LG003`, `LG020`, `23514`, `40P01`, `40001`, `57014` cancel, connection loss) propagates. The statement aborts and nothing is stored.

Return value: `jsonb` with `status` (`COMPLETED`, `REJECTED`, `KEY_REUSED`), `replayed`, `journal_transaction_id`, and `error_code`.

**Why the advisory lock is still needed.** The unique index alone guarantees G1: a second posting with the same key inserts its key row inside its own transaction, waits on the first uncommitted row, then fails and rolls back its posting. The lock serializes the replay path, so a concurrent duplicate waits and then reads the committed row instead of failing.

**Why the fingerprint is in SQL.** The fingerprint is computed from the arguments the function receives. A caller cannot supply a fingerprint that disagrees with its own payload. G3 therefore holds for any caller. Two limits apply. The fingerprint includes entry order, so the service must build entries in one canonical order. The fingerprint does not verify the actor (L1).

### 7.4 Behavior by failure type

| Failure | Stored? | Retry with the same key |
|---|---|---|
| Input validation (key syntax, kind, currency, entry count, amount range) | No | Caller may correct and retry |
| Business rejection inside the sub-block (`LG010`–`LG017`, `LG030`) | **Yes, as REJECTED** | Same rejection, marked replayed, for the same inputs |
| Same key, different financial inputs | No | `KEY_REUSED` every time |
| Cancellation, timeout, deadlock, serialization failure, connection loss | No | Runs normally |
| Deferred balance failure (`LG020`) or invariant violation (`LG001`–`LG003`, `23514`) | No | Runs normally; these alert |

### 7.5 Direct-call statement

An ordinary application caller (`ledger_app`) **cannot bypass idempotency**. It has no privilege to call
`post_journal`, and `submit_money_request` requires a valid key and enforces G1 to G5. Two bypasses remain, and
both are documented rather than hidden. An owner or superuser session can call `post_journal` directly (L3). Any
`ledger_app` session can choose any actor and key namespace (L1). Neither is closed by the database alone.

---

## 8. Identity and authorization

### 8.1 Development identity (MVP)

- The API reads an `X-Customer-ID` header and treats its value as the authenticated customer.
- This is not authentication. Any client can claim any customer ID.
- Enabled only when `APP_AUTH_MODE=development`. Configuration refuses this mode when `APP_ENV=production`.

### 8.2 Authorization is enforced in two places

1. **Service (first):** the caller must own the path account. Non-owners receive `404 NOT_FOUND`, and no call to the database is made.
2. **Database (defense in depth):** `post_journal` checks the supplied actor against the accounts, under lock (section 5.2). This stops a service bug that skips or misapplies the check from moving money against an account the supplied actor does not own. It does not verify the actor (section 8.4).

Transfers require the caller to own the source account. The destination must be an existing `ACTIVE` account.

### 8.3 Path to production authentication

The handler layer reads an `Identity` value set by middleware. Replacing the middleware with OIDC or mTLS does not change service or store code.

### 8.4 Actor identity: trace and trust boundary

**Trace (development mode):**

| Step | Component | Input | Output |
|---|---|---|---|
| 1 | Client | Request with `X-Customer-ID` | Nothing verified |
| 2 | Identity middleware | Header | `Identity{CustomerID}` in context |
| 3 | Handler | Path account and `Identity` | Calls the service |
| 4 | Service | `SELECT customer_id FROM accounts WHERE id = $1` | `404` unless it equals `Identity.CustomerID` |
| 5 | Service | `Identity.CustomerID` | `p_actor` argument to `submit_money_request` |
| 6 | Database | `p_actor` | Ownership check under lock; scope of the idempotency key; `initiated_by_customer_id` and `audit_events.actor_customer_id` |

**Who establishes identity:** the API's middleware, from an unauthenticated header. Nothing verifies it.

**Can a caller forge it?** Yes. Any client that reaches the API can send any customer ID. The database receives the ID as an argument and cannot tell where it came from.

**What the database check proves:** given the actor the caller supplied, the function refuses to debit or credit accounts that actor does not own, and it keeps idempotency scoped to that actor. It does not prove who the actor is.

**Defense in depth:** effective against one class of fault, a service bug that skips the ownership check, uses the wrong account, or gets a mismatched account from routing. It does not defend against a forged identity, a compromised `ledger_app` session, or a service that passes the wrong actor.

**Required design for a trusted boundary (not in MVP):**

1. Verify a credential before any handler: a signed token from an identity provider (signature, issuer, audience, expiry), or mTLS.
2. Derive `customer_id` only from verified claims, through a trusted subject-to-customer mapping. Headers never carry identity.
3. Restrict the `ledger_app` credential to the API process, through network policy and a secret store.
4. For the database to verify the actor itself, it would have to authenticate the identity: per-customer roles, or row-level security on an authenticated session. Both are heavy for this project. A signed per-request assertion checked in SQL moves trust to the signing key. Adopt one only when required.

### 8.5 Direct database tests for unauthorized posting

Run as `ledger_app`, calling `submit_money_request` directly, bypassing HTTP and the service. Every refusal leaves balances, entries, audit rows, and key rows unchanged, compared by counts and checksums.

| Attempt | Expected |
|---|---|
| Withdrawal from X's account, actor Y | Stored `REJECTED` `LG015` |
| Deposit into X's account, actor Y | Stored `REJECTED` `LG015` |
| Transfer whose source is X's account, actor Y | Stored `REJECTED` `LG015` |
| Reversal of a transaction touching only X's accounts, actor Y | Stored `REJECTED` `LG015` |
| Any request with NULL actor | Refused before storage with `LG015`. Nothing is written, because a key row needs a customer. |
| Withdrawal from X's account, actor X | `COMPLETED` (control) |
| Transfer from X to Y, actor X | `COMPLETED` (control: destination owner need not be the actor) |

**What these tests prove:** the function enforces ownership for whatever actor it receives, under real locks,
without HTTP, and a refusal writes no journal rows.

**What they do not prove:** that the actor is genuine; that the HTTP layer extracts identity correctly
(Phase 4); that every service path passes the actor; or that only the API holds `ledger_app`.

---

## 9. Money bounds, overflow, and clearing

### 9.1 Entry amount

`1 ≤ amount_minor ≤ AMOUNT_MAX` (`10^12`, ₦10bn). Enforced by:

- Input validation before the key lookup (`LG032`, not stored; API `422 INVALID_AMOUNT`).
- `CHECK` on `journal_entries.amount_minor` (`23514` if reached, which is an internal error).

### 9.2 Account balance

`0 ≤ balance_minor ≤ BALANCE_MAX` (`10^13`, ₦100bn). Balance is held in the customer's liability account.

- `LG012` for a candidate below zero (insufficient funds).
- `LG030` for a candidate above `BALANCE_MAX` (`BALANCE_LIMIT_EXCEEDED`). This is a business rejection and is stored.
- `CHECK` on `accounts.balance_minor` and `journal_entries.balance_after_minor` as backstops.

Why `10^13`: it is ten times `AMOUNT_MAX`, so any single entry fits well inside the balance range.

### 9.3 Overflow

- The database uses `BIGINT`, whose maximum is about `9.2 × 10^18`.
- Inputs are bounded (`|delta| ≤ 10^12` per entry, and one customer entry per account per transaction). So `balance + delta` is at most about `1.1 × 10^13`, and it never overflows.
- Bounds are checked on the candidate before it is written, so no value is ever clamped or wrapped.
- Transaction sums are at most `10 × 10^12 = 10^13`. Reconciliation and `assert_balanced` use `numeric` anyway.
- If `22003` (out of range) or a `CHECK` violation (`23514`) occurs during posting, it means the code is wrong. The statement aborts, nothing is stored, the API returns `500 INTERNAL`, and `ledger_invariant_violations_total` increments.

### 9.4 Clearing account semantics

- **Type:** `ASSET`, normal balance `DEBIT`, currency NGN, `is_settlement_clearing = true`, `customer_owned = false`.
- **Meaning:** the bank's settlement position against customer deposits. A deposit debits clearing; a withdrawal credits it.
- **Allowed balance:** the clearing account has no projection and no per-posting balance check. It is constrained by identity instead. Only customer and clearing entries exist in the MVP (TRG-2(b)). For any balanced set of postings, the clearing account's net debit equals the sum of customer liability balances. Since customer balances are `≥ 0`, clearing's net debit is `≥ 0` in any consistent ledger. A negative clearing balance would mean an invariant violation.
- **Why there is no projection.** A projection row for clearing would be locked by every money movement, serializing the whole system through one row. The identity is checked by reconciliation (§6.5, item 7) and by the concurrency tests (Phase 4), not by a per-posting lock.
- **Decision D29** records this trade-off.

### 9.5 Atomic rejection tests

Each violated bound must leave no journal header, entry, audit row, or projection change, and must leave the key row in the state §7.4 specifies.

| Test | Violation | Expected result |
|---|---|---|
| `TestAmountZeroRejected` | Entry amount 0 | `LG032` returned, nothing stored, retry with corrected amount succeeds |
| `TestAmountAboveMaxRejected` | Entry amount `10^12 + 1` | `LG032`, nothing stored |
| `TestEntryCountOverMaxRejected` | 11 entries | `LG031`, nothing stored |
| `TestDepositOverBalanceMaxRejected` | Deposit that makes balance `> 10^13` | `REJECTED LG030`; balance unchanged; zero journal rows; retry with the same key replays `REJECTED`; a new key with a smaller amount succeeds |
| `TestTransferDestinationOverMaxRejected` | Transfer whose destination would exceed the maximum | `REJECTED LG030`; source balance unchanged |
| `TestReversalOverBalanceMaxRejected` | Reversal of a withdrawal into a balance that would exceed the maximum | `REJECTED LG030`; nothing written |
| `TestDirectBalanceAboveMaxBlocked` | Owner direct UPDATE to `10^13 + 1` | `23514` |
| `TestDirectEntryAmountBlocked` | Owner direct INSERT of amount `0` | `23514` |
| `TestNonClearingSystemAccountBlocked` | Posting to a second system ledger account | `LG014` in function; direct insert `LG014` at TRG-2 |
| `TestClearingIdentityAfterConcurrency` | Concurrent mixed postings | Clearing net debit equals sum of customer balances |

---

## 10. Account states and permitted operations

| Operation | ACTIVE | FROZEN | CLOSED |
|---|---|---|---|
| View account, balance, history, statements | Yes | Yes | Yes |
| Deposit into account | Yes | No (`ACCOUNT_NOT_ACTIVE`) | No |
| Withdraw from account | Yes | No | No |
| Transfer out of account | Yes | No | No |
| Transfer into account | Yes | No | No |
| Reverse a transaction touching this account | Yes | No (`ACCOUNT_NOT_ACTIVE`) | No |
| Change status | To FROZEN or CLOSED | To ACTIVE or CLOSED | No (terminal) |

Transitions: `ACTIVE ⇄ FROZEN`, `ACTIVE → CLOSED`, `FROZEN → CLOSED`. Closing requires zero balance.
`CLOSED` is terminal. Each transition writes an audit event. A same-state request is a no-op. The
transition table is one source in `internal/ledger` and in `change_account_status`. A parity test runs one
shared table against both (Phase 3).

A frozen account accepts no entries in either direction. A reversal is an entry, so it is refused too.
To reverse on a frozen account, unfreeze it first, which is an audited step.

---

## 11. Reversal semantics

### 11.1 Eligibility

Checked in `build_reversal_entries` and `post_journal`:

1. Kind is `DEPOSIT`, `WITHDRAWAL`, or `TRANSFER` (`LG016` otherwise).
2. The original exists (`LG017`).
3. No reversal exists (`LG013`; partial unique index as backstop).
4. Every touched account is `ACTIVE` (`LG010`).
5. The actor owns at least one touched account (`LG015`).
6. Every account the reversal debits has enough funds (`LG012`) and stays under `BALANCE_MAX` (`LG030`).

Maximum reversals per original: 1.

### 11.2 Funds have already moved

The reversal asks one question: can each debited account pay now? If not, it is rejected and stored as `REJECTED`. The original history is never rewritten.

| Scenario | Debited account | Result |
|---|---|---|
| Deposit ₦5,000, nothing else; reverse | Customer, balance ₦5,000 | Allowed; balance ₦0 |
| Deposit ₦5,000, withdraw ₦4,000; reverse | Customer, balance ₦1,000 | `REJECTED LG012` |
| Withdrawal ₦2,000; reverse | Customer is credited back; clearing is debited | Allowed |
| Transfer A→B ₦5,000; B spends it; reverse | B, balance ₦0 | `REJECTED LG012` |
| Transfer A→B ₦5,000; B has ₦8,000; reverse | B, balance ₦8,000 | Allowed; B ₦3,000; A ₦5,000 |
| Transfer A→B; A closed after the transfer; reverse | A is credited | `REJECTED LG010` |

Partial reversals are not supported.

### 11.3 Concurrent reversals

Two requests reverse one original (same key, or different keys):

1. Both call `submit_money_request`. The same-key case serializes on the advisory lock.
2. Different keys: both reach `build_reversal_entries` and wait on the original header row lock.
3. The first commits its reversal. The second reads the committed reversal and is stored as `REJECTED LG013`.
4. If the header lock were bypassed, the partial unique index refuses a second reversal row.

### 11.4 Mechanics

- A reversal is a `REVERSAL` transaction with mirrored entries, linked by `reversal_of_id`, with a required reason (1–280 characters).
- The audit event records the actor, request ID, and original reference.
- The original transaction, its entries, and its audit events are unchanged.

---

## 12. Statements and history

### 12.1 Ordering and monotonicity

- Entries are ordered by `journal_entries.seq`. Section 6.3 gives the per-account claim.
- `last_posted_at` is set to `greatest(clock_timestamp(), last + 1 µs)`, so `posted_at` is strictly increasing per account.
- For one account, `seq` order equals `posted_at` order. A date boundary is a `seq` boundary.

### 12.2 Date boundaries (UTC, inclusive)

- `from` and `to` are calendar dates `YYYY-MM-DD` in UTC, both inclusive. Each must be a valid date.
- Half-open range: `posted_at >= from 00:00:00Z` and `posted_at < (to + 1 day) 00:00:00Z`.
- Omitted `from` means no lower bound (`from_ts = -infinity`). Omitted `to` means no upper bound (`to_excl_ts = infinity`).
- `from > to` is refused with `422 INVALID_DATE_RANGE`.

### 12.3 Snapshot across requests

A statement is a series of HTTP requests, and no database transaction spans them. The snapshot is carried in the cursor as sequence bounds.

**First request (no cursor):**

1. Resolve the account and check ownership (section 12.6, steps 1 and 2).
2. Compute both bounds **in one statement**, so they come from one READ COMMITTED snapshot:

   ```sql
   SELECT COALESCE(MAX(seq) FILTER (WHERE posted_at < $1), 0) AS f,
          MAX(seq)           FILTER (WHERE posted_at < $2)     AS t
     FROM ledger.journal_entries
    WHERE account_id = $3;
   ```

   `$1` is `from_ts`, or `-infinity`. `$2` is `to_excl_ts`, or `infinity`. A NULL `t` (no entries) is 0.
   - `f` is the last committed entry before the period. `t` is the last committed entry before the period's end.
   - `t ≥ f` always, because `from_ts < to_excl_ts` when `from ≤ to`, so the `t` set contains the `f` set.
3. Opening balance = `balance_after_minor` at `seq = f`, or 0 when `f = 0`.
   Closing balance = `balance_after_minor` at `seq = t`, or the opening balance when `t = f`.
4. Return the first page: entries with `f < seq ≤ t`, ordered by `seq`, limit `n + 1`.
5. Return a cursor with `{v, a, f, t, after, from, to}`, where `after` is the last returned `seq`.

**Subsequent requests:** the cursor fixes `f` and `t`. Each page is `seq > after AND seq ≤ t AND account_id = a`, ordered by `seq`. No new bounds are computed.

**Why this is consistent (visibility lemma):**

- Entries are immutable after commit. A row with `seq ≤ t` read later is the same row.
- Postings on account A are serialized by A's row lock, held until COMMIT or ROLLBACK. Entries are inserted, and their `seq` drawn, only after the lock is taken. So A's postings appear in `seq` order. An uncommitted posting on A is later in lock order than every committed one, so its `seq` exceeds `t`, which was computed from committed rows only. The first-page reads cannot see it, and later pages cannot reach it.
- This depends on the identity sequence handing values out in call order (cache 1, section 6.3).
- Rolled-back postings leave no rows, so they cannot appear.
- A new first request computes new bounds and includes everything committed before it.

A statement series therefore shows the account as of its first page. The response includes `as_of`, the server time of the first request.

### 12.4 Statement fields

Each row: `reference`, `kind`, `direction` (of this account's entry), `amount_minor`, `currency`, `posted_at`, `balance_after_minor`. Every page includes `opening_balance_minor`, `closing_balance_minor`, `as_of`, and `next_cursor` (absent on the last page). Statements contain posted activity only.

### 12.5 Transaction history

- `GET /api/v1/accounts/{account_id}/transactions`: the same bounds and cursor, without balances.
- `GET /api/v1/transactions/{transaction_id}`: the transaction, its entries, reversal links, and audit summary. Visible only to a caller who owns an involved account; otherwise `404`.

Page size default 50, maximum 200.

### 12.6 Cursor validation and ownership

Applied in this order on every page request:

| Step | Check | Failure |
|---|---|---|
| 1 | Identity present | `401 UNAUTHENTICATED` |
| 2 | Path account is owned by the identity | `404 NOT_FOUND` (no detail leaks) |
| 3 | `from` and `to` are strict `YYYY-MM-DD` valid dates; `from ≤ to` | `400 INVALID_DATE` or `422 INVALID_DATE_RANGE` |
| 4 | `limit` is an integer in `1..200` | `400 INVALID_LIMIT` |
| 5 | Cursor, if present: at most 512 bytes, base64url, JSON, `v = 1` | `400 INVALID_CURSOR` |
| 6 | Cursor `a` equals the path account | `400 INVALID_CURSOR` |
| 7 | Cursor integers satisfy `0 ≤ f ≤ after ≤ t` | `400 INVALID_CURSOR` |
| 8 | Cursor `from` and `to` equal the request's, or are absent from the request | `400 INVALID_CURSOR` |
| 9 | Query runs with the cursor's bounds | Ownership is checked again in step 2 for every page |

The cursor is not signed. A forged cursor can select only a `seq` range within an account the caller already
owns. Authorization comes from steps 2 and 6, not from the cursor. Signing would add tamper-evidence, which
is not a security requirement here, so it is not in the MVP.

### 12.7 Statement edge cases (tested in Phase 5)

| Case | Required result |
|---|---|
| Empty account, no `from` or `to` | `f = t = 0`; zero items; opening and closing 0; no `next_cursor` |
| Empty date range inside an active account | `t = f`; zero items; opening equals closing |
| Range entirely before the first entry | Zero items; opening 0 |
| `from` set, entries before it | Opening equals `balance_after` at `f` |
| In-flight transfer between A and B, uncommitted | Statements on A and on B exclude both legs |
| Same transfer after COMMIT | Statements on A and B include both legs; a series started earlier still excludes them |
| Rollback after sequence allocation | Gap in `seq`; statement row count equals the number of committed entries; running balances consistent. Tests must not assume contiguous `seq`. |
| Cursor for account B used on A's route | `400 INVALID_CURSOR` |
| Forged cursor with `after` outside `[f, t]` | `400 INVALID_CURSOR` |
| Non-owner, any route | `404 NOT_FOUND` |

---

## 13. API contract (summary)

Base path `/api/v1`. JSON. Money-moving routes require `Idempotency-Key`. Every request may carry
`X-Request-ID`, which is generated if absent and returned in every response.

| Method | Path | Idempotency | Purpose |
|---|---|---|---|
| POST | `/customers` | Not idempotent; duplicate email → `409 EMAIL_EXISTS` | Create customer |
| GET | `/customers/{customer_id}` | n/a | Own customer |
| POST | `/accounts` | Not idempotent (section 17) | Create account |
| GET | `/accounts/{account_id}` | n/a | Account details |
| GET | `/accounts/{account_id}/balance` | n/a | Projected balance |
| PATCH | `/accounts/{account_id}/status` | Idempotent by definition | Change status |
| POST | `/accounts/{account_id}/deposits` | **Key required** | Deposit |
| POST | `/accounts/{account_id}/withdrawals` | **Key required** | Withdrawal |
| POST | `/transfers` | **Key required** | Transfer |
| POST | `/transactions/{transaction_id}/reversals` | **Key required** | Reversal |
| GET | `/accounts/{account_id}/transactions` | n/a | History |
| GET | `/accounts/{account_id}/statement` | n/a | Statement |
| GET | `/transactions/{transaction_id}` | n/a | Transaction detail |
| GET | `/healthz` | n/a | Liveness |
| GET | `/readyz` | n/a | Readiness |
| GET | `/metrics` | n/a | Metrics (not public) |

**Money-moving responses.** A `COMPLETED` outcome returns `201` with the journal transaction, its
reference, `posted_at`, and the resulting `balance_after_minor` for the requesting account. A replay returns
the same status and body, with `Idempotent-Replayed: true`. The body is rebuilt from immutable rows, so it
matches the original. A `REJECTED` outcome returns the status for its error code (section 5.6). A replayed
rejection is identical, with the same header. `KEY_REUSED` returns `422 IDEMPOTENCY_KEY_REUSED`.

**Request IDs and replay equality (rule R1).**

- `X-Request-ID` is per HTTP request. It is taken from the incoming header if it is valid, otherwise generated. It is always returned as a response header, and it is never part of a body-equality check.
- Success bodies on money-moving routes contain no request ID field. Their content is the journal transaction, entries, and balances, rebuilt from immutable rows.
- Error bodies contain `error.request_id`, set to the request ID of the current HTTP request. For a replayed rejection, this field differs from the original response.
- **Replay equality:** a replay is identical to the original response in status code and in every body field, except `error.request_id`. Headers differ by design: `X-Request-ID` is new, and `Idempotent-Replayed: true` is added.
- The originating request ID is stored once, in `journal_transactions.request_id` and `audit_events.request_id`. Replays write no audit event, so the audit trail keeps the original request ID.
- Replay-equality tests compare the body after removing `error.request_id`, and compare the header set separately.

**Error body:**

```json
{
  "error": {
    "code": "INSUFFICIENT_FUNDS",
    "message": "Account balance is lower than the requested amount.",
    "request_id": "3f2a..."
  }
}
```

Codes are a closed enum in `internal/http`. Unexpected errors return `500 INTERNAL` with a fixed message, and the cause is logged with the request ID. Full OpenAPI specification: Phase 6.

---

## 14. Observability and operations

- **Logs:** `log/slog`. Fields: `request_id`, `method`, `route`, `status`, `duration_ms`, and IDs. Amounts appear only in audit events. Never logged: any DSN, the `Authorization` header, request bodies.
- **Metrics:** request count and latency by route and status class; posting outcomes by kind and code; idempotency outcomes (`replayed`, `KEY_REUSED`); reversal count; retry count by SQLSTATE; `ledger_invariant_violations_total` (`LG001`–`LG003`, `LG020`, `22003`, `23514` on posting paths; should stay zero); pool stats; reconciliation mismatch gauge. Labels are bounded enums only.
- **Health:** `/healthz` does not touch the database. `/readyz` pings with a short timeout.
- **Shutdown:** on SIGINT or SIGTERM, stop accepting connections, wait up to 15 s for in-flight requests, then close the pool.

| | Operational log | Financial audit trail |
|---|---|---|
| Destination | stdout | `audit_events` |
| Purpose | Operations | Authoritative record |
| Retention | Operator-defined | Permanent, insert only |
| Written | Best effort | In the posting transaction |

---

## 15. Security: roles, ownership, and privileges

### 15.1 Roles

| Role | Login | Attributes | Owns | Memberships | Used by |
|---|---|---|---|---|---|
| `ledger_owner` | No | `NOSUPERUSER NOCREATEDB NOCREATEROLE NOBYPASSRLS` | Schema `ledger` and every object in it | None | Nothing directly. Functions and migrations run as this role. |
| `ledger_migrator` | Yes | Same as above | Nothing | Member of `ledger_owner` with `INHERIT FALSE`, `SET TRUE` | `cmd/migrate` only |
| `ledger_app` | Yes | Same as above | Nothing | None | The API |
| `ledger_readonly` | Yes | Same as above | Nothing | None | `cmd/reconcile` |
| `postgres` | Yes (superuser) | Superuser | Everything | n/a | Bootstrap script only. Never by the app. |

### 15.2 Bootstrap (run once, as `postgres`, on a fresh volume)

The Compose init script runs only when the data directory is empty. Passwords come from environment variables. It performs, in order:

1. `CREATE ROLE ledger_owner NOLOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOBYPASSRLS`.
2. `CREATE ROLE ledger_migrator LOGIN ...`, `ledger_app LOGIN ...`, and `ledger_readonly LOGIN ...`, with the same attributes.
3. `CREATE SCHEMA ledger AUTHORIZATION ledger_owner`.
4. `GRANT ledger_owner TO ledger_migrator WITH INHERIT FALSE, SET TRUE`.
5. `REVOKE CREATE ON SCHEMA public FROM PUBLIC`, and `REVOKE TEMPORARY ON DATABASE <db> FROM PUBLIC`.
6. `ALTER DEFAULT PRIVILEGES FOR ROLE ledger_owner IN SCHEMA ledger REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC`, so new functions are not executable by `PUBLIC`.
7. `GRANT CONNECT ON DATABASE <db> TO ledger_migrator, ledger_app, ledger_readonly`.

Syntax for step 4 requires PostgreSQL 16 or later. The installed server is 17.5. Syntax to be verified in Phase 2.

### 15.3 How migrations produce the right owner

1. `cmd/migrate` opens one connection as `ledger_migrator`, with `search_path = ledger` in the connection options.
2. On **every** new connection, a pgx `AfterConnect` hook runs `SET ROLE ledger_owner`. If it fails, the process exits with code 1. A once-per-pool `SET ROLE` is not sufficient, because `database/sql` may return a different connection.
3. The goose **library** (`github.com/pressly/goose/v3`) runs `Up` or `Down` on that pool. The goose version table is created in `ledger` and owned by `ledger_owner`.
4. Migration files contain no `OWNER TO`, no `SET ROLE`, and no `SET SESSION AUTHORIZATION`. Objects are owned by the session role, which is `ledger_owner`.
5. Because the migrator has `INHERIT FALSE`, a migration that forgets `SET ROLE` cannot create or alter ledger objects. Permission is denied. This is a deliberate fail-closed property, and a test confirms it.
6. After `Up` or `Down` succeeds, `cmd/migrate` runs the catalog audit in §15.4. Any mismatch is a failure, and the process exits with code 1.

### 15.4 Catalog acceptance (inspected, not assumed)

These checks run against `pg_catalog` in a Phase 2 and Phase 3 test:

| Check | Query target | Expected |
|---|---|---|
| Schema owner | `pg_namespace` for `ledger` | `ledger_owner` |
| Relation owners | `pg_class` where namespace is `ledger` (tables, indexes, sequences) | All `ledger_owner` |
| Function owners | `pg_proc` where namespace is `ledger` | All `ledger_owner`; posting functions have `prosecdef = true` and `proconfig` containing `search_path=ledger, pg_catalog` |
| Objects owned by other roles | `pg_class`, `pg_proc`, `pg_type`, `pg_namespace` | No object owned by `ledger_migrator`, `ledger_app`, or `ledger_readonly` |
| Default ACL | `pg_default_acl` | Function EXECUTE revoked from `PUBLIC` for `ledger_owner` |
| Role attributes | `pg_roles` | `ledger_owner`, `ledger_migrator`, `ledger_app`, `ledger_readonly` all have `rolsuper = false`, `rolcreaterole = false`, `rolcreatedb = false`, `rolbypassrls = false`; `ledger_owner` has `rolcanlogin = false` |
| Memberships | `pg_auth_members` | Exactly one row: `ledger_migrator` member of `ledger_owner`, `inherit_option = false`, `set_option = true`. No membership rows for `ledger_app` or `ledger_readonly`. |
| Function EXECUTE matrix | `has_function_privilege` for each function as `ledger_app` | True only for `create_account`, `submit_money_request`, `change_account_status` |
| Table privilege matrix | `has_table_privilege` for each table as `ledger_app` | `SELECT` on ledger tables; `INSERT` only on `customers`; no INSERT, UPDATE, DELETE, or TRUNCATE on journal, audit, accounts, ledger accounts, or idempotency keys |
| Public schema | `has_schema_privilege('public', ..., 'CREATE')` for `ledger_app` | False |

Behavioral checks (each must fail with `42501` unless noted):

- As `ledger_app`: `SET ROLE ledger_owner`, `SET ROLE ledger_migrator`, `SET SESSION AUTHORIZATION postgres`, `CREATE ROLE x`, `CREATE TABLE ledger.probe (...)`, `ALTER TABLE ledger.accounts OWNER TO ledger_app`, `DROP TABLE ledger.accounts`.
- As `ledger_migrator` without `SET ROLE`: `CREATE TABLE ledger.probe (...)` → `42501`.
- As `ledger_migrator` after `SET ROLE ledger_owner`: the same `CREATE TABLE ledger.probe` succeeds, and the resulting table is owned by `ledger_owner`. (This shows the migration path works.)

### 15.5 Runtime privilege guard (API startup)

Before serving, the API checks its own identity and refuses to start unless:

- `current_user = 'ledger_app'`.
- `rolsuper`, `rolcreaterole`, `rolcreatedb`, and `rolbypassrls` are all false.
- `pg_has_role(current_user, 'ledger_owner', 'MEMBER')` and the same for `ledger_migrator` are both false.
- `current_user` owns no relation or function in schema `ledger`, and no object in `public`.

The API loads only `DATABASE_URL`. It never reads the migrator or read-only DSN. The guard stops
misconfiguration, such as pointing `DATABASE_URL` at the migrator. The grants remain the enforcement.

### 15.6 Other controls

- Parameterized SQL only (pgx placeholders and sqlc). No string concatenation.
- Request body limit 64 KiB. Unknown JSON fields rejected.
- Server timeouts: read-header 5 s, read 10 s, write 15 s, idle 60 s.
- Secrets only from environment variables. `.env` is git-ignored. `.env.example` has placeholders only.
- Container runs as non-root with a read-only root filesystem.
- The API never returns SQLSTATE details. Codes map to the closed enum (section 5.6).
- `SECURITY DEFINER` functions: no dynamic SQL, schema-qualified names, pinned `search_path`, `EXECUTE` granted only where §5.1 says.

---

## 16. Architecture decision records

| # | Decision | Alternatives | Why |
|---|---|---|---|
| D1 | Integer minor units (`BIGINT`) for money | `NUMERIC(19,4)`, `float64` (rejected) | Exact and fast. One currency with exponent 2 needs no decimal type. |
| D2 | Journal is the source of truth; `balance_minor` is a projection | Balance-only table; event sourcing | Matches the model; fast reads. |
| D3 | Posting functions are the only write path; deferred triggers are the balance backstop | Application-only checks; triggers alone | Locking, funds checks, projections, and audit stay in one transaction, and triggers catch bypass. |
| D4 | One ledger account per customer account | One shared liability account | Per-account statements and reconciliation read directly from entries. |
| D5 | READ COMMITTED with explicit row locks in ascending `id` order | SERIALIZABLE with retries | Predictable locks. Per-account `seq` order equals commit order. |
| D6 | Idempotency lock is a transaction-scoped advisory lock on `(actor, key)`, inside the money-moving function; unique index as backstop | Go-side lock; `ON CONFLICT` only | Moves the lock into the database, so it applies to every caller (revision 4). |
| D7 | Business rejections stored as `REJECTED` under the key | Do not store | A retry cannot succeed only because funds arrived later. |
| D8 | Reversal as a new transaction; original header locked; partial unique index | Edit or delete the original; status column | Preserves history. The database enforces one reversal per original. |
| D9 | Derived transaction status | Stored status column | Keeps posted rows immutable. |
| D10 | Keyset pagination on `seq`, bounded by values in the cursor | Offset pagination; open snapshot across requests | Stable across requests, with no transaction across HTTP calls. |
| D11 | `404` for non-owned resources | `403` | Does not reveal which accounts exist. |
| D12 | Development header behind a middleware seam | Full auth now; no auth | Authorization is testable now, without claiming production security. |
| D13 | `ledger` package has no I/O | Domain logic in the service | Fast unit tests for accounting rules. |
| D14 | Authorization and funds checks duplicated in the posting function, under the lock | Go-only checks | Defends against service bugs. Does not defend against a forged actor (section 8.4). |
| D15 | Idempotency only on money-moving routes; creation not idempotent; status change idempotent by definition | Generic idempotency on every route | Matches scope and avoids a schema that contradicts the API. |
| D16 | Frozen accounts accept no entries, including reversals | Reversals allowed on frozen accounts | A reversal must not bypass a freeze. |
| D17 | `balance_after_minor` on each customer entry | Window functions over history | Constant-cost statement pages. |
| D18 | `posted_at` strictly monotonic per account | Plain `now()` | Date filtering becomes a `seq` range. |
| D19 | Ledger triggers are `ENABLE ALWAYS` | Default enablement | Still fire under replication-role settings. |
| D20 | Actor identity is a caller-supplied argument; MVP uses an unauthenticated development header | Verified identity now | Keeps scope honest. The trusted design is in section 8.4. |
| D21 | **Revised.** Only `submit_money_request` is executable by `ledger_app` for money movement. It implements the full idempotency state machine (G1–G6). `post_journal` and `build_reversal_entries` are internal. | Keep Go-orchestrated idempotency with `record_idempotency_outcome` (revision 3) | Revision 3 still let `ledger_app` call `post_journal` directly, so idempotency was service-enforced only. This closes that path. |
| D22 | Amount bounds, one entry per account, lowercase email enforced in the database | Go validation only | These rules protect money or uniqueness and must hold for direct calls. |
| D23 | Statement bounds computed in one statement, carried in the cursor, with a visibility lemma | Multi-statement reads; open snapshot across requests | One snapshot for both bounds, with no transaction across requests. |
| D24 | API refuses to start under a privileged or non-app role | Trust the configuration | Turns misconfiguration into a startup failure. |
| D25 | Idempotency stores references to immutable rows, not response bodies. Replays rebuild the response. | Store response body (revision 3) | A stored body is caller-supplied data. Rebuilding from immutable rows keeps the database authoritative and removes a second copy of financial state. |
| D26 | Fingerprint computed in SQL over financial inputs | Caller-supplied fingerprint | A caller cannot supply a fingerprint that disagrees with its payload. |
| D27 | Dedicated `ledger` schema owned by `ledger_owner`; `ledger_migrator` has `INHERIT FALSE` and uses `SET ROLE` | Objects in `public`; migrator owns objects | Ownership is explicit and checkable. Shadowing risk is removed. Fail closed when `SET ROLE` is missing. |
| D28 | `BALANCE_MAX = 10^13`, `AMOUNT_MAX = 10^12`, `ENTRIES_MAX = 10`, enforced in SQL | Unbounded `BIGINT` | Overflow becomes impossible by construction, and limits are testable. |
| D29 | Clearing account has no projection; its identity is verified by reconciliation and concurrency tests | Projection row locked by every movement | A shared projection row would serialize all money movement. |
| D30 | Cursor is versioned, validated in a fixed order, and not signed | Signed cursor | Authorization does not depend on the cursor; signing adds no safety property the requirements need. |

---

## 17. Approval checklist, accepted risks, and review status

This section is the only place open decisions are listed. The plan refers here.

### 17.1 Decisions requiring approval

**Approval rule:** Phase 2 does not start until every item has an explicit response, either approving it
as stated or specifying a change. Silence is not approval. The "Default" column is the recommended
answer, which you must still confirm.

| # | Decision | Default | Section | Changed in this revision? |
|---|---|---|---|---|
| 1 | Posting functions are the only write path, with authorization and funds checks duplicated in SQL | Yes | §5, D3, D14 | No |
| 2 | Frozen accounts accept no entries, including reversals | Yes | §10, D16 | No |
| 3 | Idempotency limited to money-moving routes; creation not idempotent | Yes | §7.1, D15 | No |
| 4 | Business rejections stored under the key | Yes | §7.4, D7 | No |
| 5 | Reversals of spent funds are rejected; no partial reversals | Yes | §11.2 | No |
| 6 | Migration library: goose v3 library, no CLI dependency; alternative golang-migrate | goose v3 library | §15.3, plan | Clarified (library vs CLI) |
| 7 | Role model in §15.1, with bootstrap in §15.2 | As written | §15 | Specified in detail |
| 8 | Idempotency keys never expire in the MVP | Yes | §7.2 L4 | No |
| 9 | Development identity header `X-Customer-ID`, MVP only | Accept | §8.4 | No |
| 10 | One reversal per original | Yes | §11.1 | No |
| 11 | Statement time zone UTC | Yes | §12.2 | No |
| 12 | No hash-chained journal in the MVP | Yes | §5.5 | No |
| 13 | Git identity for the first commit | Ask at Phase 2 start | plan | No |
| 14 | Host port for the project database | `5433` | plan | No |
| 15 | `submit_money_request` as the only money-moving entry point; `post_journal` internal | Yes | §5.1, §7.5, D21 | **New** |
| 16 | Stored outcomes reference immutable rows; replay bodies rebuilt; no stored response body | Yes | §7, D25 | **New** |
| 17 | Dedicated `ledger` schema, `SET ROLE` migration flow, `INHERIT FALSE` migrator | Yes | §15.2 to §15.4, D27 | **New** |
| 18 | `AMOUNT_MAX = 10^12`, `BALANCE_MAX = 10^13`, `ENTRIES_MAX = 10` | Yes | §9, D28 | **New** |
| 19 | Clearing account has no projection; identity-based check | Yes | §9.4, D29 | **New** |
| 20 | Cursor validation order and unsigned cursors | Yes | §12.6, D30 | **New** |

### 17.2 Risks accepted for the MVP

These are intentionally accepted. Each is a stated limitation, not a hidden gap.

1. **Unauthenticated identity.** Any client can claim a customer ID (§8.4). Trust rests on the network and on the API.
2. **Application credential is posting authority.** A `ledger_app` session can post for any actor's accounts (L1). A stolen credential is an incident.
3. **Owner-level tampering is not prevented.** Owners and superusers can disable triggers, set the marker, and edit rows. Only reconciliation detects this, after the fact (§5.5).
4. **Owner-level idempotency bypass.** Owner sessions can post without keys (L3).
5. **Account creation can duplicate accounts** after a lost response (§7.1).
6. **Statements are as of the first page.** Later postings appear only in new series (§12.3).
7. **No hash chain or external audit shipping.** Edits by an owner who recomputes balances are not provably detectable (§17.1, item 12).
8. **Reconciliation detects, never repairs.**
9. **Projection equality and clearing identity are not constraints** (§5.4). They rely on the posting function and on reconciliation.
10. **Keys never expire** (L4).
11. **Single currency and single system account.** No FX, no fees, no suspense account.
12. **`sqlc` and PL/pgSQL (unverified).** Expected: `sqlc` reads function signatures from the schema and generates calls to the three public functions. Whether it accepts PL/pgSQL bodies and the `jsonb` and `numeric` parameter types is unverified. Phase 2 must confirm it, and fall back to hand-written calls via pgx if not.
13. **Windows toolchain.** The race detector requires cgo and a C compiler. A MinGW `gcc` is present on this machine. A working race test is not yet run.

### 17.3 Review status (revision 4)

- **Reviewed and changed:** idempotency boundary (§5, §7, D21, D25, D26); role ownership and migration flow (§15, D27); financial bounds and clearing (§9, D28, D29); statement edge cases and cursor validation (§12, D30); plan consistency (plan, §17.1).
- **Verified by running:** the PowerShell `fmt` and `fmt-check` scripts and `go vet` against a scratch Go module, with recorded exit codes (plan, environment baseline). `go test -race` was accepted by the toolchain against a scratch module with no tests, which is not a race test.
- **Not verified:** every database claim in this document. No migration, function, trigger, role, or test has been run against PostgreSQL. Each guarantee is a design until its acceptance test passes.
- **Not changed:** scope, stack (Go, PostgreSQL, sqlc, pgx, Docker, goose), and the educational framing.
