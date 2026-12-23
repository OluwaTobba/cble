# Security review (Phase 6)

Scope: the code and database at the Phase 6 commit. This is an educational project, not a production banking
product, and this review is not a penetration test. Each finding has a disposition: **Fixed** (changed and
tested), **Accepted** (a documented limit for the MVP, with the reason), or **Open** (future work).

Evidence is named by test or command. Where a claim rests on reading code only, it says so.

## 1. SQL injection surface

| Surface | Finding | Disposition |
|---|---|---|
| Application queries | Every query is either sqlc-generated (`internal/store/db`) or one of three hand-written calls that use `$1` placeholders: `service.ledgerAccountOf`, `store.ReadRuntimeIdentity`, `store.AuditOwnership`. A search for `Sprintf` and `+` building SQL in non-test, non-generated code finds none. | No issue |
| `SET ROLE` in `store.applySession` | The role name is concatenated, through `pgx.Identifier.Sanitize()`. The value comes from code (`"ledger_owner"` in `cmd/migrate`), never from a request or the environment. | Accepted. Not reachable from input. |
| Dynamic SQL inside functions | The catalog scan finds no `EXECUTE` of a built string and no `format()` in any `ledger` function body. Query run against the live database; see section 6. | No issue |
| JSON entries | `submit_money_request` takes entries as `jsonb` and reads fields with `->>` casts to `uuid`, `bigint`, and text. A malformed value raises a cast error, not a different query. | No issue |
| Customer-controlled strings | Descriptions, reasons, names, and emails are bound parameters. Constraints (length, lower-case email) are enforced by `CHECK`. | No issue |

## 2. Secret logging

| Item | Finding | Disposition |
|---|---|---|
| DSNs in logs | `config.Config.String()` prints `database=[redacted] migrate=[redacted]` (existing test). `cmd/api` logs the config only through `String()`. | No issue |
| DSNs in errors | `store.NewPool` replaces a parse error with a fixed message. A failed connection shows host, user, and database, and no password. **Tested** by `TestPoolErrorsDoNotEchoPassword`, for both a malformed URL and a refused connection. | Fixed in Phase 2. Test added in Phase 6. |
| DSNs in config errors | `LoadReconcile` and `Load` return fixed messages that name the variable, never its value. **Tested** by `TestLoadReconcileErrorDoesNotEchoDSN`. | No issue |
| Request bodies | No log call reads a request body. The access log has `request_id`, `method`, `route`, `status`, and `duration_ms`. Verified by reading every `logger.*` call (9 call sites). | No issue |
| `Authorization` header | The API does not read it. It is not logged. | No issue |
| Passwords in the repository | `.env` is git-ignored and `.env.example` has placeholders. CI generates role passwords at run time and masks them (`::add-mask::`). The CI job's PostgreSQL **superuser** password is a constant in `ci.yml`, for a container that exists only for that job. | Accepted. A scanner may flag the constant; it protects nothing outside the job. |
| Request ID as log-injection vector | Incoming `X-Request-ID` is accepted only if it matches `^[A-Za-z0-9._-]{1,64}$`; otherwise a random one replaces it. | No issue |

## 3. Error leakage

| Item | Finding | Disposition |
|---|---|---|
| SQLSTATE and SQL text | Responses carry a closed code and a fixed message. Internal causes go to the log with the request ID. The `INTERNAL` message names the operation only. **Tested** by the replay and rejection tests, which compare full bodies, and by `TestBackendTerminatedMidCallStoresNothing`, which gets a plain 503. | No issue |
| Lost database connection | Before Phase 6, a connection closed mid-call came back as `500 INTERNAL`. It now maps to `503 UNAVAILABLE` (timeouts, `57P*`, `08*`, network and EOF errors). | **Fixed.** Test: `TestBackendTerminatedMidCallStoresNothing`. |
| Slow handler | The request timeout used to cancel the context only. A handler that did not honour it left the client waiting until the 15 s write timeout. The middleware now answers `503 UNAVAILABLE` at the deadline and discards late writes. | **Fixed.** Tests: `TestSlowHandlerReturns503`, `TestFastHandlerPassesThroughTimeout`, `TestHandlerPanicReachesServer`. |
| Readiness | `/readyz` returns `{"status":"unavailable"}`. The cause is logged. | No issue (existing test). |
| Oversized body | `413 PAYLOAD_TOO_LARGE`, standard body. | **Tested** by `TestOversizedBodyReturns413`. |
| Panics | A panic in a handler is re-raised on the request goroutine, where `net/http` recovers it and logs the stack. The client gets a closed connection, not a stack trace. | No issue |

## 4. Authorization gaps

| # | Gap | Disposition |
|---|---|---|
| A1 | **Identity is a request header.** `X-Customer-ID` is not authentication. Anyone who can reach the API can act as any customer. Production configuration refuses this mode (`APP_AUTH_MODE=development` with `APP_ENV=production` fails at startup, existing test). | Accepted for the MVP. Architecture 8.3 and 17.2. |
| A2 | **`POST /customers` needs no identity** and is not rate limited. | Accepted. Same reason as A1. |
| A3 | **Email enumeration.** The `409 EMAIL_EXISTS` answer on the unauthenticated create route tells a caller whether an email is registered. | Accepted for the MVP. Future work: authentication and rate limiting. |
| A4 | **Destination existence oracle.** A transfer to an account that does not exist returns `404`. A transfer to an existing account that is frozen or closed returns a stored `422 ACCOUNT_NOT_ACTIVE`. A caller can tell the two apart. Account IDs are random UUIDs, so guessing is impractical. | Accepted. |
| A5 | **The actor is an argument to the database functions.** `ledger_app` can call `submit_money_request` with any customer ID. The database cannot authenticate end users. Anyone who holds the `ledger_app` credential can act as any customer. | Accepted. Architecture 8.4 sets this trust boundary. The controls are the privilege guard at startup and that no other role is available to the app. |
| A6 | **No rate limiting or lockout anywhere.** | Accepted (educational scope). Open for production. |
| A7 | **`/metrics` is on the API listener.** Labels carry no identifiers (see section 7), but the route is unauthenticated. | Accepted. The OpenAPI description says to restrict it at the network layer. A separate listener is Open. |
| A8 | **Statement cursors are not signed.** A forged cursor can pick a `seq` range inside an account the caller owns and nothing else. **Tested** by `TestCursorTamperWithinOwnedAccountAccepted` and `TestCursorWrongAccountRejected`. | Accepted. Architecture 12.6. |
| A9 | **Object-level authorization.** Every account-scoped and transaction-scoped route answers `404` to a non-owner, and ownership is checked before any other input. **Tested** by `TestNonOwnerAllRoutesNotFound` across ten routes, including a malformed cursor from a non-owner. | No issue |
| A10 | **Idempotency keys** are unique per customer, so one customer's key cannot replay another's result. By schema (`UNIQUE (customer_id, idempotency_key)`) and by the function's lookup, which filters on `customer_id = p_actor` (read in `0008_functions_public.sql`). No HTTP test uses one key from two customers. | No issue (by construction). |
| A11 | **Transaction detail** shows other parties' account IDs and balances to nobody. Legs on accounts the caller does not own show only direction and amount. **Tested** by `TestTransactionDetailShowsOwnLegsOnly`. | No issue |

## 5. Owner-level limitations (architecture 5.5)

The database cannot stop its owner, a migrator who assumes the owner role, or a superuser. They can disable
triggers, set the posting marker by hand, replace functions, or edit data. The controls are outside the database:
no application role has these rights, and reconciliation detects the damage.

| Attempt | Evidence | Result |
|---|---|---|
| `ledger_app` writes to ledger or audit tables, calls the internal functions, or escalates | `TestLeastPrivilegeForbiddenStatements` (61 statements, each `42501`), `TestLeastPrivilegeLockTableDenied`, `TestAppCannotCallPostJournal`, `TestAppCannotCallBuildReversalEntries` | Refused |
| Owner updates or deletes a committed row, or truncates | `TestUpdateDeleteTruncateBlocked` | Refused by trigger (`LG001`) |
| Owner appends an entry to a committed transaction without the marker | `TestOwnerAppendWithoutMarkerRejected` | Refused (`LG002`) |
| Owner appends after setting the marker by hand | `TestOwnerAppendWithMarkerIsCharacterization` | **Succeeds.** A balanced pair passes the deferred check. Recorded as a limit. |
| Owner disables triggers and edits a balance, a chain value, an amount, or a clearing leg | `TestReconcileProjectionDrift`, `TestReconcileChainDrift`, `TestReconcileUnbalancedTransaction`, `TestReconcileClearingIdentityDrift` | **Succeeds in the database, and reconciliation reports it** with the account or transaction, expected, observed, and delta |
| A role with `REPLICATION` bypasses triggers | `TestReplicationRoleDoesNotBypassGuards` | Triggers are `ENABLE ALWAYS`; no bypass |

Open: a hash-chained journal would make owner-level edits detectable without a full recomputation (architecture
section 17, item 12).

## 6. SECURITY DEFINER review

Catalog inventory of the `ledger` schema from the running database (owner, definer flag, `proconfig`, and the
roles with `EXECUTE`). Every function is owned by `ledger_owner`, has `search_path=ledger, pg_catalog` pinned,
and is not executable by `PUBLIC`.

| Function | Definer | `EXECUTE` | Why it is a definer, and what it must not do |
|---|---|---|---|
| `submit_money_request` | Yes | `ledger_app` | The one public posting entry point. Validates input; takes an advisory lock on (actor, key); stores the outcome; calls the internal functions. Reviewed for: no dynamic SQL, schema-qualified names, rejects a null or unknown actor before storage, and stores only the listed business codes. Caveat A5: the actor is an argument. |
| `create_account` | Yes | `ledger_app` | Creates an account for the caller. Refuses any customer other than the actor (`LG015`). No dynamic SQL. Caveat A5. |
| `change_account_status` | Yes | `ledger_app` | Applies a validated transition and writes the audit event. Refuses a non-owner (`LG015`), an invalid transition (`LG018`), and a close with a balance (`LG019`). Caveat A5. |
| `post_journal` | Yes | none | Internal. Locks accounts in ascending order, checks status, currency, bounds, funds, and authorization, then writes the header, entries, projection, and audit event. Not callable by `ledger_app` (**tested**). |
| `build_reversal_entries` | Yes | none | Internal. Locks the original and returns mirrored entries. Not callable by `ledger_app` (**tested**). |
| `check_transaction_balance`, `check_entry_balance` | Yes | none (trigger use only) | Deferred constraint triggers that run at `COMMIT`. They are definers so that the check can call `assert_balanced` when the committing session is `ledger_app`, which has no `EXECUTE` on it. Before this, commit failed with `42501`. They take no arguments from the caller; they read the row that fired them. |
| `assert_balanced` | No (invoker) | none | Called by the two definer triggers above. |
| `guard_journal_transaction_insert`, `guard_journal_entry_insert`, `guard_account_projection`, `forbid_change`, `posting_marker` | No (invoker) | none | Trigger and helper functions that only read session state and raise errors. They need no elevated rights. |

This matches architecture 5.2 and 5.3, which make a function a definer "where they touch tables the caller may not write" and name the deferred balance checks as definers. The guard triggers touch no table, so they are invokers.

Checks run in this phase: `TestCatalogFunctionAttributes` and `TestAllFunctionsPinSearchPath` (Phase 3) assert the
pinned `search_path`; the catalog query behind this table found no function with `EXECUTE` for `PUBLIC`, and
none whose source builds a statement with `EXECUTE` or `format()`. The query is a regular expression over `prosrc`,
so it is evidence and not proof; the migration files were also searched.

## 7. Metrics and cardinality

Labels are route patterns, status classes, posting kinds, outcome names, and SQLSTATE codes from fixed lists.
Values outside a list collapse to `other`. **Tested** by `TestMetricLabelsCarryNoIdentifiers` (no database; paths
containing UUIDs and amounts) and `TestMetricsFromRealTraffic` (real postings; no UUID or number in any label, and
none of the test's own account, transaction, or customer IDs appear anywhere in the output).

## 8. Other findings

| # | Finding | Disposition |
|---|---|---|
| O1 | **Toolchain vulnerability GO-2026-6809** (`crypto/x509`, reachable through `http.Server`) was an accepted, time-boxed exception until 2026-11-02. | **Fixed.** Toolchain is `go1.26.12`; `govulncheck ./...` reports no vulnerabilities (exit 0). The first GitHub run then found **GO-2026-6859** (HTTP/1 server crash through `MaxBytesReader`, reachable from `decodeJSON`) in go1.26.10, fixed in go1.26.11. go1.26.11 was pinned 4 days after release, as an exception to the two-week rule. It has since passed two weeks. GitHub then found **GO-2026-7052** (`net/http`, excessive CPU, HTTP/2 writer) in go1.26.11, fixed in go1.26.12. That release was 13 days old when pinned, one day short of the rule, so it was also pinned as an exception, which ends on 2026-12-22. |
| O2 | `GRANT` and `REVOKE` by `ledger_app` do not fail. PostgreSQL answers a role without grant option with a warning and changes nothing. | Accepted. **Tested** that no privilege changed: `TestLeastPrivilegeGrantAndRevokeChangeNothing`. |
| O3 | **GitHub Actions** are pinned by commit SHA, with the tag in a comment. The workflow has `permissions: contents: read`. The first run failed at lint on GO-2026-6859 (see O1); the fixed run was reported green. The container smoke job and the weekly schedule have since run on GitHub, and the schedule caught GO-2026-7052 (O1). | No issue |
| O4 | **TLS.** The API serves plain HTTP. Compose DSNs use `sslmode=disable` on the private network. Production configuration refuses `sslmode=disable`. | Accepted. Terminate TLS in front of the API. |
| O5 | **Reconciliation mismatch gauge** (architecture 14) is not exported. `cmd/reconcile` is a one-shot command with no process to hold a gauge. | Open. Options: a textfile collector, or a scheduled job that pushes the count. |
| O6 | **Container hardening.** `api` and `reconcile` run as UID 65532 on `scratch` with a read-only root filesystem and `no-new-privileges`. The `migrate` service does not set `read_only`. | Open (low). |
| O7 | **Dependencies.** `govulncheck` and `staticcheck` pass. Module versions are pinned in `go.mod`. New in this phase: `gopkg.in/yaml.v3 v3.0.1`, test-only. | No issue |
| O8 | **Transaction reference collisions** (an availability and integrity defect, not a confidentiality one). References were 8 random hex characters; a collision returned `500` to an innocent request near 100,000 transactions. | **Fixed** by migration 0010 (sequence-backed). A 5 minute stress run made 89,318 transactions with 89,318 distinct references. Side effect: references now reveal ordering and volume. Nothing authorizes by reference; lookups use UUIDs with ownership checks. |
| O9 | **Published ports listened on all interfaces.** `compose.yaml` exposed the API, which trusts `X-Customer-ID`, and PostgreSQL to the local network. | **Fixed.** Both bind to `127.0.0.1`. Checked with `docker compose config`. |
| O10 | **A lock-wait timeout returned `500 INTERNAL`.** When many requests queue on one account row, a wait can pass `lock_timeout` (3 s) and PostgreSQL answers `55P03`. The service did not recognise it, so a client saw a server error for ordinary contention, and 97 of 100 queued requests did on a starved host. | **Fixed.** `55P03` maps to `503 UNAVAILABLE` (retry with the same key), and the statement is aborted so nothing is stored. `CONTENTION` stays for exhausted deadlock retries. Test: `TestLockTimeoutIsUnavailableNotInternal`, which fails with a 500 when the mapping is removed. |

## 9. Summary

- **Fixed in Phase 6:** the lost-connection mapping (section 3), the request timeout (section 3), the toolchain vulnerability (O1), reference collisions (O8), the port bindings (O9), and the lock-timeout mapping (O10).
- **Accepted with a reason:** the `SET ROLE` concatenation, the CI throwaway superuser password, A1 to A8, O2, O3, and O4.
- **Open follow-ups:** a separate metrics listener (A7), rate limiting (A6), the reconciliation gauge (O5), `read_only` on the migrate container (O6), and a hash-chained journal (section 5).
