package dbtest

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func TestPostJournalBalancesAndBalanceAfter(t *testing.T) {
	pool := appPool(t)
	clearing := clearingLedger(t, pool)
	c := newCustomer(t, pool)
	a := newAccount(t, pool, c)

	journal := deposit(t, pool, clearing, a, 500000, "dep-1")

	if got := balanceOf(t, pool, a); got != 500000 {
		t.Fatalf("projection = %d, want 500000", got)
	}
	var after int64
	if err := pool.QueryRow(ctxFor(t),
		`SELECT balance_after_minor FROM ledger.journal_entries WHERE journal_transaction_id = $1 AND account_id = $2`,
		journal, a.ID).Scan(&after); err != nil {
		t.Fatalf("balance_after: %v", err)
	}
	if after != 500000 {
		t.Fatalf("balance_after_minor = %d, want 500000", after)
	}
	var debits, credits int64
	if err := pool.QueryRow(ctxFor(t), `
		SELECT coalesce(sum(amount_minor) FILTER (WHERE direction='DEBIT'),0),
		       coalesce(sum(amount_minor) FILTER (WHERE direction='CREDIT'),0)
		  FROM ledger.journal_entries WHERE journal_transaction_id = $1`, journal).Scan(&debits, &credits); err != nil {
		t.Fatalf("sums: %v", err)
	}
	if debits != credits || debits != 500000 {
		t.Fatalf("debits=%d credits=%d, want both 500000", debits, credits)
	}
}

// TestDeferredBalanceFailsAtCommit inserts a header and one unbalanced entry in one transaction.
// Each statement succeeds on its own. COMMIT must fail with LG020, and nothing may persist.
func TestDeferredBalanceFailsAtCommit(t *testing.T) {
	pool := appPool(t)
	clearing := clearingLedger(t, pool)
	id := uuid.New()
	ctx := ctxFor(t)

	tx := ownerTx(t, id)
	if _, err := tx.Exec(ctx, `INSERT INTO ledger.journal_transactions (id, reference, kind, currency, posted_at)
		VALUES ($1, $2, 'DEPOSIT', 'NGN', now())`, id, "TXN-DEFER-"+id.String()); err != nil {
		t.Fatalf("header insert: %v", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO ledger.journal_entries (journal_transaction_id, ledger_account_id, account_id,
		currency, direction, amount_minor, balance_after_minor, posted_at)
		VALUES ($1, $2, NULL, 'NGN', 'DEBIT', 100, NULL, now())`, id, clearing); err != nil {
		t.Fatalf("entry insert: %v", err)
	}
	err := tx.Commit(ctx)
	wantCode(t, err, "LG020")

	if n := count(t, pool, `SELECT count(*) FROM ledger.journal_transactions WHERE id = $1`, id); n != 0 {
		t.Fatalf("header persisted after failed commit: %d", n)
	}
}

// TestLoneEntryAutocommitFails: a header inserted alone in autocommit fails at its own commit, because it
// has no entries. The deferred check runs at that commit, and nothing persists.
func TestLoneEntryAutocommitFails(t *testing.T) {
	pool := appPool(t)
	id := uuid.New()
	ctx := ctxFor(t)
	conn := ownerConnWithMarker(t, id)
	_, err := conn.Exec(ctx, `INSERT INTO ledger.journal_transactions (id, reference, kind, currency, posted_at)
		VALUES ($1, $2, 'DEPOSIT', 'NGN', now())`, id, "TXN-LONE-"+id.String())
	wantCode(t, err, "LG020")
	if n := count(t, pool, `SELECT count(*) FROM ledger.journal_transactions WHERE id = $1`, id); n != 0 {
		t.Fatalf("lone header persisted: %d", n)
	}
}

func TestAppRoleCannotInsertEntries(t *testing.T) {
	pool := appPool(t)
	_, err := pool.Exec(ctxFor(t), `INSERT INTO ledger.journal_entries (journal_transaction_id, ledger_account_id,
		currency, direction, amount_minor, posted_at) VALUES ($1, $2, 'NGN', 'DEBIT', 1, now())`,
		uuid.New(), clearingLedger(t, pool))
	wantCode(t, err, "42501")
}

// TestOwnerAppendWithoutMarkerRejected appends an entry to a committed transaction with no posting marker.
func TestOwnerAppendWithoutMarkerRejected(t *testing.T) {
	pool := appPool(t)
	clearing := clearingLedger(t, pool)
	c := newCustomer(t, pool)
	a := newAccount(t, pool, c)
	journal := deposit(t, pool, clearing, a, 100, "append-nomarker")

	owner := ownerConnWithMarker(t, uuid.Nil)
	_, err := owner.Exec(ctxFor(t), `INSERT INTO ledger.journal_entries (journal_transaction_id, ledger_account_id,
		currency, direction, amount_minor, posted_at) VALUES ($1, $2, 'NGN', 'DEBIT', 100, now())`,
		journal, clearing)
	wantCode(t, err, "LG002")
}

// TestOwnerAppendWithMarkerIsCharacterization documents a known limit (architecture 5.5). An owner who sets
// the posting marker by hand can append a balanced pair to a committed transaction, and the deferred check
// accepts it. The test passes when the append succeeds. It exists so the limit is recorded, not hidden.
func TestOwnerAppendWithMarkerIsCharacterization(t *testing.T) {
	pool := appPool(t)
	clearing := clearingLedger(t, pool)
	c := newCustomer(t, pool)
	a := newAccount(t, pool, c)
	journal := deposit(t, pool, clearing, a, 100, "append-marker")

	tx := ownerTx(t, journal)
	ctx := ctxFor(t)
	for _, dir := range []string{"DEBIT", "CREDIT"} {
		if _, err := tx.Exec(ctx, `INSERT INTO ledger.journal_entries (journal_transaction_id, ledger_account_id,
			currency, direction, amount_minor, posted_at) VALUES ($1, $2, 'NGN', $3, 7, now())`,
			journal, clearing, dir); err != nil {
			t.Fatalf("append %s: %v", dir, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("balanced append should commit under the owner limit: %v", err)
	}
}

func TestUpdateDeleteTruncateBlocked(t *testing.T) {
	pool := appPool(t)
	clearing := clearingLedger(t, pool)
	c := newCustomer(t, pool)
	a := newAccount(t, pool, c)
	journal := deposit(t, pool, clearing, a, 100, "immut")
	ctx := ctxFor(t)
	owner := ownerConnWithMarker(t, uuid.Nil)

	_, err := owner.Exec(ctx, `UPDATE ledger.journal_entries SET amount_minor = 1 WHERE journal_transaction_id = $1`, journal)
	wantCode(t, err, "LG001")
	_, err = owner.Exec(ctx, `DELETE FROM ledger.journal_entries WHERE journal_transaction_id = $1`, journal)
	wantCode(t, err, "LG001")
	_, err = owner.Exec(ctx, `UPDATE ledger.journal_transactions SET description = 'x' WHERE id = $1`, journal)
	wantCode(t, err, "LG001")
	_, err = owner.Exec(ctx, `DELETE FROM ledger.audit_events WHERE journal_transaction_id = $1`, journal)
	wantCode(t, err, "LG001")
	_, err = owner.Exec(ctx, `TRUNCATE ledger.journal_entries`)
	wantCode(t, err, "LG001")

	_, err = pool.Exec(ctx, `UPDATE ledger.journal_entries SET amount_minor = 1`)
	wantCode(t, err, "42501")
	_, err = pool.Exec(ctx, `DELETE FROM ledger.audit_events`)
	wantCode(t, err, "42501")
}

// TestReplicationRoleDoesNotBypassGuards: ENABLE ALWAYS keeps the guards active under replica mode (D19).
func TestReplicationRoleDoesNotBypassGuards(t *testing.T) {
	pool := appPool(t)
	clearing := clearingLedger(t, pool)
	c := newCustomer(t, pool)
	a := newAccount(t, pool, c)
	journal := deposit(t, pool, clearing, a, 100, "replica")

	super := superConn(t)
	ctx := ctxFor(t)
	if _, err := super.Exec(ctx, "SET session_replication_role = replica"); err != nil {
		t.Fatalf("set replica: %v", err)
	}
	_, err := super.Exec(ctx, `UPDATE ledger.journal_entries SET amount_minor = 1 WHERE journal_transaction_id = $1`, journal)
	wantCode(t, err, "LG001")
}

func TestDirectBalanceUpdateBlocked(t *testing.T) {
	pool := appPool(t)
	c := newCustomer(t, pool)
	a := newAccount(t, pool, c)
	ctx := ctxFor(t)

	_, err := pool.Exec(ctx, `UPDATE ledger.accounts SET balance_minor = 999 WHERE id = $1`, a.ID)
	wantCode(t, err, "42501")

	owner := ownerConnWithMarker(t, uuid.Nil)
	_, err = owner.Exec(ctx, `UPDATE ledger.accounts SET balance_minor = 999 WHERE id = $1`, a.ID)
	wantCode(t, err, "LG003")
}

func TestAccountDeleteBlocked(t *testing.T) {
	pool := appPool(t)
	c := newCustomer(t, pool)
	a := newAccount(t, pool, c)
	owner := ownerConnWithMarker(t, uuid.Nil)
	_, err := owner.Exec(ctxFor(t), `DELETE FROM ledger.accounts WHERE id = $1`, a.ID)
	wantCode(t, err, "LG001")
}

// TestEntryShapeMismatches runs three shape violations in separate transactions, each with the marker set to
// a new header whose insert succeeds. Every entry must be refused with LG014.
func TestEntryShapeMismatches(t *testing.T) {
	pool := appPool(t)
	clearing := clearingLedger(t, pool)
	c := newCustomer(t, pool)
	a := newAccount(t, pool, c)
	other := newAccount(t, pool, c)
	ctx := ctxFor(t)

	cases := []struct {
		name   string
		ledger uuid.UUID
		acct   *uuid.UUID
	}{
		{"customer entry without account", a.Ledger, nil},
		{"system entry with account", clearing, &a.ID},
		{"account paired with another account's ledger", other.Ledger, &a.ID},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			id := uuid.New()
			tx := ownerTx(t, id)
			if _, err := tx.Exec(ctx, `INSERT INTO ledger.journal_transactions (id, reference, kind, currency, posted_at)
				VALUES ($1, $2, 'DEPOSIT', 'NGN', now())`, id, "TXN-SHAPE-"+id.String()); err != nil {
				t.Fatalf("header: %v", err)
			}
			_, err := tx.Exec(ctx, `INSERT INTO ledger.journal_entries (journal_transaction_id, ledger_account_id,
				account_id, currency, direction, amount_minor, balance_after_minor, posted_at)
				VALUES ($1, $2, $3, 'NGN', 'DEBIT', 1, NULL, now())`, id, tc.ledger, tc.acct)
			wantCode(t, err, "LG014")
		})
	}
}

func TestCurrencyMismatchRejected(t *testing.T) {
	pool := appPool(t)
	clearing := clearingLedger(t, pool)
	id := uuid.New()
	ctx := ctxFor(t)
	tx := ownerTx(t, id)
	if _, err := tx.Exec(ctx, `INSERT INTO ledger.journal_transactions (id, reference, kind, currency, posted_at)
		VALUES ($1, $2, 'DEPOSIT', 'NGN', now())`, id, "TXN-CCY-"+id.String()); err != nil {
		t.Fatalf("header: %v", err)
	}
	// The guard trigger (TRG-2) runs before the foreign key check, so a currency that differs from the header
	// is refused with LG011 even when it is unlisted.
	_, err := tx.Exec(ctx, `INSERT INTO ledger.journal_entries (journal_transaction_id, ledger_account_id,
		currency, direction, amount_minor, posted_at) VALUES ($1, $2, 'USD', 'DEBIT', 1, now())`, id, clearing)
	wantCode(t, err, "LG011")
}

// TestNegativeAndOverMaxBalanceRejectedByCheck sets the marker so the projection guard passes, then tries
// balances outside [0, 10^13]. The CHECK constraint must refuse both.
func TestNegativeAndOverMaxBalanceRejectedByCheck(t *testing.T) {
	pool := appPool(t)
	c := newCustomer(t, pool)
	a := newAccount(t, pool, c)
	ctx := ctxFor(t)
	for _, v := range []string{"-1", "10000000000001"} {
		tx := ownerTx(t, uuid.New())
		_, err := tx.Exec(ctx, "UPDATE ledger.accounts SET balance_minor = "+v+" WHERE id = $1", a.ID)
		wantCode(t, err, "23514")
	}
}

// TestAmountBoundsByCheck: entry amounts 0, -1, and 10^12+1 fail the CHECK, after the guard triggers pass.
func TestAmountBoundsByCheck(t *testing.T) {
	pool := appPool(t)
	clearing := clearingLedger(t, pool)
	ctx := ctxFor(t)
	for _, amt := range []string{"0", "-1", "1000000000001"} {
		id := uuid.New()
		tx := ownerTx(t, id)
		if _, err := tx.Exec(ctx, `INSERT INTO ledger.journal_transactions (id, reference, kind, currency, posted_at)
			VALUES ($1, $2, 'DEPOSIT', 'NGN', now())`, id, "TXN-AMT-"+id.String()); err != nil {
			t.Fatalf("header: %v", err)
		}
		_, err := tx.Exec(ctx, "INSERT INTO ledger.journal_entries (journal_transaction_id, ledger_account_id,"+
			" currency, direction, amount_minor, posted_at) VALUES ($1, $2, 'NGN', 'DEBIT', "+amt+", now())",
			id, clearing)
		wantCode(t, err, "23514")
	}
}

// TestOneCustomerEntryPerAccount: the submit path refuses a duplicate account before the lookup (LG014, not
// stored). A direct insert that repeats an account is refused by the deferred check at COMMIT (LG020).
func TestOneCustomerEntryPerAccount(t *testing.T) {
	pool := appPool(t)
	clearing := clearingLedger(t, pool)
	c := newCustomer(t, pool)
	a := newAccount(t, pool, c)

	_, err := submit(t, pool, c, "dup-"+a.ID.String(), "TRANSFER", nil, "", []entry{
		customerLeg(a, "DEBIT", 10), customerLeg(a, "CREDIT", 10),
	})
	wantCode(t, err, "LG014")

	id := uuid.New()
	ctx := ctxFor(t)
	tx := ownerTx(t, id)
	if _, err := tx.Exec(ctx, `INSERT INTO ledger.journal_transactions (id, reference, kind, currency, posted_at)
		VALUES ($1, $2, 'TRANSFER', 'NGN', now())`, id, "TXN-DUP-"+id.String()); err != nil {
		t.Fatalf("header: %v", err)
	}
	for _, dir := range []string{"DEBIT", "CREDIT"} {
		if _, err := tx.Exec(ctx, `INSERT INTO ledger.journal_entries (journal_transaction_id, ledger_account_id,
			account_id, currency, direction, amount_minor, balance_after_minor, posted_at)
			VALUES ($1, $2, $3, 'NGN', $4, 10, 0, now())`, id, a.Ledger, a.ID, dir); err != nil {
			t.Fatalf("entry %s: %v", dir, err)
		}
	}
	wantCode(t, tx.Commit(ctx), "LG020")
	_ = clearing
}

// TestEntryCountBounds: a request with one entry or eleven entries is refused before the key lookup (LG031),
// so it is not stored. A header with a single entry, written directly, fails at COMMIT (LG020).
func TestEntryCountBounds(t *testing.T) {
	pool := appPool(t)
	clearing := clearingLedger(t, pool)
	c := newCustomer(t, pool)
	a := newAccount(t, pool, c)

	_, err := submit(t, pool, c, "count-1", "DEPOSIT", nil, "", []entry{clearingLeg(clearing, "DEBIT", 5)})
	wantCode(t, err, "LG031")

	var eleven []entry
	for i := 0; i < 11; i++ {
		eleven = append(eleven, clearingLeg(clearing, "DEBIT", 1))
	}
	_, err = submit(t, pool, c, "count-11", "DEPOSIT", nil, "", eleven)
	wantCode(t, err, "LG031")

	id := uuid.New()
	ctx := ctxFor(t)
	tx := ownerTx(t, id)
	if _, err := tx.Exec(ctx, `INSERT INTO ledger.journal_transactions (id, reference, kind, currency, posted_at)
		VALUES ($1, $2, 'DEPOSIT', 'NGN', now())`, id, "TXN-COUNT-"+id.String()); err != nil {
		t.Fatalf("header: %v", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO ledger.journal_entries (journal_transaction_id, ledger_account_id,
		account_id, currency, direction, amount_minor, balance_after_minor, posted_at)
		VALUES ($1, $2, $3, 'NGN', 'CREDIT', 5, 5, now())`, id, a.Ledger, a.ID); err != nil {
		t.Fatalf("entry: %v", err)
	}
	wantCode(t, tx.Commit(ctx), "LG020")
}

func TestEmailMustBeLowercase(t *testing.T) {
	pool := appPool(t)
	_, err := pool.Exec(ctxFor(t), `INSERT INTO ledger.customers (full_name, email) VALUES ('X', 'Mixed@Example.test')`)
	wantCode(t, err, "23514")
}

func TestSecondReversalRowRejected(t *testing.T) {
	pool := appPool(t)
	clearing := clearingLedger(t, pool)
	c := newCustomer(t, pool)
	a := newAccount(t, pool, c)
	original := deposit(t, pool, clearing, a, 100, "orig-2rev")
	ctx := ctxFor(t)

	first := uuid.New()
	tx := ownerTx(t, first)
	if _, err := tx.Exec(ctx, `INSERT INTO ledger.journal_transactions (id, reference, kind, currency, reversal_of_id,
		reversal_reason, posted_at) VALUES ($1, $2, 'REVERSAL', 'NGN', $3, 'first', now())`,
		first, "TXN-R1-"+first.String(), original); err != nil {
		t.Fatalf("first reversal header: %v", err)
	}
	for _, dir := range []string{"CREDIT", "DEBIT"} {
		if _, err := tx.Exec(ctx, `INSERT INTO ledger.journal_entries (journal_transaction_id, ledger_account_id,
			currency, direction, amount_minor, posted_at) VALUES ($1, $2, 'NGN', $3, 100, now())`,
			first, clearing, dir); err != nil {
			t.Fatalf("first reversal entry: %v", err)
		}
	}
	// Two clearing legs of 100 balance each other, so the first reversal is balanced. The second reversal
	// header then collides on the partial unique index.
	second := uuid.New()
	if _, err := tx.Exec(ctx, "SELECT set_config('ledger.posting_id', $1, true)", second.String()); err != nil {
		t.Fatalf("marker: %v", err)
	}
	_, err := tx.Exec(ctx, `INSERT INTO ledger.journal_transactions (id, reference, kind, currency, reversal_of_id,
		reversal_reason, posted_at) VALUES ($1, $2, 'REVERSAL', 'NGN', $3, 'second', now())`,
		second, "TXN-R2-"+second.String(), original)
	wantCode(t, err, "23505")
}

func TestIdentityCacheIsOne(t *testing.T) {
	pool := appPool(t)
	rows, err := pool.Query(ctxFor(t), `SELECT sequencename, cache_size FROM pg_sequences WHERE schemaname = 'ledger'`)
	if err != nil {
		t.Fatalf("pg_sequences: %v", err)
	}
	defer rows.Close()
	seen := 0
	for rows.Next() {
		var name string
		var cache int64
		if err := rows.Scan(&name, &cache); err != nil {
			t.Fatalf("scan: %v", err)
		}
		seen++
		if cache != 1 {
			t.Fatalf("sequence %s cache_size = %d, want 1 (architecture 6.3)", name, cache)
		}
	}
	if seen < 3 {
		t.Fatalf("expected identity sequences for entries, audit, and the reference table; found %d", seen)
	}
}

// ownerConnWithMarker opens a dedicated session as ledger_owner. A non-nil marker is set at session level,
// so it persists across autocommit statements on this connection. The connection closes on cleanup.
func ownerConnWithMarker(t *testing.T, marker uuid.UUID) *pgx.Conn {
	t.Helper()
	ctx := ctxFor(t)
	conn, err := pgx.Connect(ctx, requireEnv(t, "TEST_MIGRATOR_DATABASE_URL"))
	if err != nil {
		t.Fatalf("owner connect: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	if _, err := conn.Exec(ctx, "SET ROLE ledger_owner"); err != nil {
		t.Fatalf("set role: %v", err)
	}
	if marker != uuid.Nil {
		if _, err := conn.Exec(ctx, "SELECT set_config('ledger.posting_id', $1, false)", marker.String()); err != nil {
			t.Fatalf("set marker: %v", err)
		}
	}
	return conn
}
