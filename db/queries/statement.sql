-- Read queries for statements, history, transaction detail, and the reversal ownership pre-check (architecture 12).
-- All reads. Nothing here writes ledger tables.

-- name: StatementBounds :one
-- Computes f (last entry before the period) and t (last entry before the period end) in one statement, so both
-- come from one READ COMMITTED snapshot (architecture 12.3). A NULL from_ts means no lower bound (-infinity); a
-- NULL to_excl_ts means no upper bound (infinity).
SELECT COALESCE(MAX(seq) FILTER (WHERE posted_at < COALESCE(sqlc.narg(from_ts)::timestamptz, '-infinity')), 0)::bigint AS f,
       COALESCE(MAX(seq) FILTER (WHERE posted_at < COALESCE(sqlc.narg(to_excl_ts)::timestamptz, 'infinity')), 0)::bigint AS t
  FROM ledger.journal_entries
 WHERE account_id = sqlc.arg(account_id)::uuid;

-- name: BalanceAfterSeq :one
SELECT balance_after_minor
  FROM ledger.journal_entries
 WHERE seq = sqlc.arg(seq)::bigint AND account_id = sqlc.arg(account_id)::uuid;

-- name: AccountEntriesPage :many
-- Entries of one account with seq in (after_seq, to_seq], in seq order. The caller asks for one row more than
-- the page size to learn whether a next page exists.
SELECT e.seq,
       e.direction,
       e.amount_minor,
       e.currency,
       e.posted_at,
       e.balance_after_minor,
       j.id AS transaction_id,
       j.reference,
       j.kind
  FROM ledger.journal_entries e
  JOIN ledger.journal_transactions j ON j.id = e.journal_transaction_id
 WHERE e.account_id = sqlc.arg(account_id)::uuid
   AND e.seq > sqlc.arg(after_seq)::bigint
   AND e.seq <= sqlc.arg(to_seq)::bigint
 ORDER BY e.seq
 LIMIT sqlc.arg(page_limit)::int;

-- name: CallerInvolvedInTransaction :one
-- True when the customer owns at least one account touched by the transaction (architecture 12.5, 11.1 rule 5).
SELECT EXISTS (
    SELECT 1
      FROM ledger.journal_entries e
      JOIN ledger.accounts a ON a.id = e.account_id
     WHERE e.journal_transaction_id = sqlc.arg(transaction_id)::uuid
       AND a.customer_id = sqlc.arg(customer_id)::uuid
) AS involved;

-- name: TransactionEntries :many
SELECT seq, account_id, direction, amount_minor, balance_after_minor
  FROM ledger.journal_entries
 WHERE journal_transaction_id = sqlc.arg(transaction_id)::uuid
 ORDER BY seq;

-- name: ReversalsOf :many
SELECT id
  FROM ledger.journal_transactions
 WHERE reversal_of_id = sqlc.arg(transaction_id)::uuid;

-- name: TransactionAudit :many
SELECT event_type, occurred_at
  FROM ledger.audit_events
 WHERE journal_transaction_id = sqlc.arg(transaction_id)::uuid
 ORDER BY seq;
