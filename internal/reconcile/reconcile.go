// Package reconcile runs read-only consistency checks over the ledger (architecture 6.5). It never writes. The
// caller supplies the session: cmd/reconcile passes a read-only, repeatable-read transaction on a ledger_readonly
// connection, so every check sees one snapshot. Each discrepancy is written as one JSON line.
package reconcile

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Querier is satisfied by pgx.Tx and *pgxpool.Pool.
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// Discrepancy is one finding. Expected, observed, and delta are integers in minor units where the check compares
// amounts. Timestamps are RFC 3339 strings. Delta is null where a difference has no meaning.
type Discrepancy struct {
	Check         string     `json:"check"`
	AccountID     *uuid.UUID `json:"account_id,omitempty"`
	TransactionID *uuid.UUID `json:"transaction_id,omitempty"`
	EntrySeq      *int64     `json:"entry_seq,omitempty"`
	Expected      any        `json:"expected"`
	Observed      any        `json:"observed"`
	Delta         any        `json:"delta"`
}

// Run executes every check, writes one JSON line per discrepancy to out, and returns how many were found.
func Run(ctx context.Context, q Querier, out io.Writer) (int, error) {
	checks := []func(context.Context, Querier) ([]Discrepancy, error){
		balanceChecks,
		chainCheck,
		lastPostedCheck,
		globalTotals,
		transactionChecks,
		clearingIdentity,
	}
	enc := json.NewEncoder(out)
	total := 0
	for _, check := range checks {
		found, err := check(ctx, q)
		if err != nil {
			return total, err
		}
		for _, d := range found {
			if err := enc.Encode(d); err != nil {
				return total, fmt.Errorf("write discrepancy: %w", err)
			}
			total++
		}
	}
	return total, nil
}

// rowsOf runs a query and calls fn for each row. It closes the rows and reports their error.
func rowsOf(ctx context.Context, q Querier, sql string, fn func(pgx.Rows) error) error {
	rows, err := q.Query(ctx, sql)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := fn(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// balanceChecks compares each customer account's projection with its entries (architecture 6.5, items 1 and 2).
func balanceChecks(ctx context.Context, q Querier) ([]Discrepancy, error) {
	const sql = `
		SELECT a.id, a.balance_minor,
		       COALESCE(SUM(CASE WHEN e.direction = 'CREDIT' THEN e.amount_minor ELSE -e.amount_minor END), 0)::bigint,
		       (SELECT x.balance_after_minor FROM ledger.journal_entries x
		         WHERE x.account_id = a.id ORDER BY x.seq DESC LIMIT 1)
		  FROM ledger.accounts a
		  LEFT JOIN ledger.journal_entries e ON e.account_id = a.id
		 GROUP BY a.id, a.balance_minor
		 ORDER BY a.id`
	var out []Discrepancy
	err := rowsOf(ctx, q, sql, func(rows pgx.Rows) error {
		var (
			id              uuid.UUID
			balance, summed int64
			lastAfter       *int64
		)
		if err := rows.Scan(&id, &balance, &summed, &lastAfter); err != nil {
			return err
		}
		if summed != balance {
			out = append(out, Discrepancy{Check: "balance_sum", AccountID: &id,
				Expected: summed, Observed: balance, Delta: balance - summed})
		}
		var last int64
		if lastAfter != nil {
			last = *lastAfter
		}
		if last != balance {
			out = append(out, Discrepancy{Check: "balance_last_entry", AccountID: &id,
				Expected: last, Observed: balance, Delta: balance - last})
		}
		return nil
	})
	return out, err
}

// chainCheck verifies that each entry's balance_after equals the previous entry's balance_after plus its signed
// amount, starting from 0 (architecture 6.5, item 3).
func chainCheck(ctx context.Context, q Querier) ([]Discrepancy, error) {
	const sql = `
		SELECT e.seq, e.account_id, e.balance_after_minor,
		       COALESCE(LAG(e.balance_after_minor) OVER w, 0)
		         + CASE WHEN e.direction = 'CREDIT' THEN e.amount_minor ELSE -e.amount_minor END
		  FROM ledger.journal_entries e
		 WHERE e.account_id IS NOT NULL
		WINDOW w AS (PARTITION BY e.account_id ORDER BY e.seq)
		 ORDER BY e.seq`
	var out []Discrepancy
	err := rowsOf(ctx, q, sql, func(rows pgx.Rows) error {
		var (
			seq, observed, expected int64
			account                 uuid.UUID
		)
		if err := rows.Scan(&seq, &account, &observed, &expected); err != nil {
			return err
		}
		if observed != expected {
			out = append(out, Discrepancy{Check: "chain", AccountID: &account, EntrySeq: &seq,
				Expected: expected, Observed: observed, Delta: observed - expected})
		}
		return nil
	})
	return out, err
}

// lastPostedCheck verifies accounts.last_posted_at against the latest entry (architecture 6.5, item 4).
func lastPostedCheck(ctx context.Context, q Querier) ([]Discrepancy, error) {
	const sql = `
		SELECT a.id, a.last_posted_at,
		       (SELECT max(e.posted_at) FROM ledger.journal_entries e WHERE e.account_id = a.id)
		  FROM ledger.accounts a
		 WHERE a.last_posted_at IS DISTINCT FROM
		       (SELECT max(e.posted_at) FROM ledger.journal_entries e WHERE e.account_id = a.id)
		 ORDER BY a.id`
	var out []Discrepancy
	err := rowsOf(ctx, q, sql, func(rows pgx.Rows) error {
		var (
			id           uuid.UUID
			last, latest *time.Time
		)
		if err := rows.Scan(&id, &last, &latest); err != nil {
			return err
		}
		out = append(out, Discrepancy{Check: "last_posted_at", AccountID: &id,
			Expected: timeOrNil(latest), Observed: timeOrNil(last)})
		return nil
	})
	return out, err
}

// globalTotals verifies that all debits equal all credits (architecture 6.5, item 5).
func globalTotals(ctx context.Context, q Querier) ([]Discrepancy, error) {
	const sql = `
		SELECT COALESCE(SUM(amount_minor) FILTER (WHERE direction = 'DEBIT'), 0)::bigint,
		       COALESCE(SUM(amount_minor) FILTER (WHERE direction = 'CREDIT'), 0)::bigint
		  FROM ledger.journal_entries`
	var debits, credits int64
	if err := q.QueryRow(ctx, sql).Scan(&debits, &credits); err != nil {
		return nil, err
	}
	if debits == credits {
		return nil, nil
	}
	return []Discrepancy{{Check: "global_totals", Expected: credits, Observed: debits, Delta: debits - credits}}, nil
}

// transactionChecks verifies each transaction's entry count and balance (architecture 6.5, item 6).
func transactionChecks(ctx context.Context, q Querier) ([]Discrepancy, error) {
	const sql = `
		SELECT j.id,
		       COUNT(e.id)::int,
		       COALESCE(SUM(e.amount_minor) FILTER (WHERE e.direction = 'DEBIT'), 0)::bigint,
		       COALESCE(SUM(e.amount_minor) FILTER (WHERE e.direction = 'CREDIT'), 0)::bigint
		  FROM ledger.journal_transactions j
		  LEFT JOIN ledger.journal_entries e ON e.journal_transaction_id = j.id
		 GROUP BY j.id
		 ORDER BY j.id`
	var out []Discrepancy
	err := rowsOf(ctx, q, sql, func(rows pgx.Rows) error {
		var (
			id              uuid.UUID
			count           int32
			debits, credits int64
		)
		if err := rows.Scan(&id, &count, &debits, &credits); err != nil {
			return err
		}
		if count < 2 || count > 10 {
			out = append(out, Discrepancy{Check: "transaction_entry_count", TransactionID: &id,
				Expected: "2..10", Observed: count})
		}
		if debits != credits {
			out = append(out, Discrepancy{Check: "transaction_balance", TransactionID: &id,
				Expected: credits, Observed: debits, Delta: debits - credits})
		}
		return nil
	})
	return out, err
}

// clearingIdentity verifies that the clearing account's net debit equals the sum of customer balances
// (architecture 9.4 and 6.5, item 7).
func clearingIdentity(ctx context.Context, q Querier) ([]Discrepancy, error) {
	const sql = `
		SELECT COALESCE((SELECT SUM(balance_minor) FROM ledger.accounts), 0)::bigint,
		       COALESCE((SELECT SUM(CASE WHEN e.direction = 'DEBIT' THEN e.amount_minor ELSE -e.amount_minor END)
		                   FROM ledger.journal_entries e
		                   JOIN ledger.ledger_accounts l ON l.id = e.ledger_account_id
		                  WHERE l.is_settlement_clearing), 0)::bigint`
	var customers, clearing int64
	if err := q.QueryRow(ctx, sql).Scan(&customers, &clearing); err != nil {
		return nil, err
	}
	if customers == clearing {
		return nil, nil
	}
	return []Discrepancy{{Check: "clearing_identity", Expected: customers, Observed: clearing,
		Delta: clearing - customers}}, nil
}

func timeOrNil(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UTC().Format(time.RFC3339Nano)
}
