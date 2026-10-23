-- Handwritten SQL for the application (architecture 2, Phase 4). Writes to money tables go only through the
-- posting functions. Reads and customer creation are direct.

-- name: InsertCustomer :one
INSERT INTO ledger.customers (full_name, email)
VALUES ($1, $2)
RETURNING id, full_name, email, created_at;

-- name: GetCustomer :one
SELECT id, full_name, email, created_at
  FROM ledger.customers
 WHERE id = $1;

-- name: GetAccount :one
SELECT id, customer_id, account_number, currency, status, balance_minor, closed_at
  FROM ledger.accounts
 WHERE id = $1;

-- name: GetClearingLedgerID :one
SELECT id
  FROM ledger.ledger_accounts
 WHERE is_settlement_clearing AND currency = 'NGN';

-- name: CreateAccount :one
SELECT ledger.create_account($1, $2, $3);

-- name: ChangeAccountStatus :one
SELECT ledger.change_account_status($1, $2, $3, $4);

-- name: SubmitMoneyRequest :one
-- Nullable arguments use sqlc.narg so that absent values are sent as SQL NULL, not as empty strings or zero UUIDs.
SELECT ledger.submit_money_request(
    sqlc.arg(actor)::uuid,
    sqlc.arg(idempotency_key)::text,
    sqlc.arg(request_id)::text,
    sqlc.arg(kind)::text,
    sqlc.narg(currency)::char(3),
    sqlc.narg(description)::text,
    sqlc.narg(reversal_of)::uuid,
    sqlc.narg(reversal_reason)::text,
    sqlc.narg(entries)::jsonb
);

-- name: GetJournalView :one
SELECT j.id,
       j.reference,
       j.kind,
       j.currency,
       j.description,
       j.posted_at,
       j.reversal_of_id,
       coalesce((SELECT sum(e.amount_minor) FILTER (WHERE e.direction = 'DEBIT')
                   FROM ledger.journal_entries e
                  WHERE e.journal_transaction_id = j.id), 0)::bigint AS amount_minor
  FROM ledger.journal_transactions j
 WHERE j.id = $1;

-- name: GetEntryBalanceAfter :one
SELECT balance_after_minor
  FROM ledger.journal_entries
 WHERE journal_transaction_id = $1 AND account_id = $2;

-- name: GetAccountBalance :one
SELECT balance_minor FROM ledger.accounts WHERE id = $1;
