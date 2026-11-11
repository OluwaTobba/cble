package tests

import (
	"context"
	"net/http"
	"testing"

	"github.com/jackc/pgx/v5"
)

// readonlyTx opens the read-only, repeatable-read transaction that cmd/reconcile uses.
func readonlyTx(t *testing.T) pgx.Tx {
	t.Helper()
	pool := readonlyPool(t)
	tx, err := pool.BeginTx(context.Background(), pgx.TxOptions{
		IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly,
	})
	if err != nil {
		t.Fatalf("begin readonly tx: %v", err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	return tx
}

// TestReconcileCleanDatabase: the committed ledger reconciles with no discrepancies. The checks run as
// ledger_readonly in one read-only transaction.
func TestReconcileCleanDatabase(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)
	b := e.newAccount(c)
	e.deposit(c, a, "rc-clean-1", 1000)
	e.transfer(c, a, b, "rc-clean-2", 250)
	if res := e.withdraw(c, b, "rc-clean-3", 50); res.Status != http.StatusCreated {
		t.Fatalf("withdraw: %d %s", res.Status, res.Body)
	}

	lines := reconcileLines(t, readonlyTx(t))
	if len(lines) != 0 {
		t.Fatalf("clean database reported discrepancies:\n%s", dump(lines))
	}
}

// TestReconcileReadOnlyRole: cmd/reconcile's role cannot write, and the checks run inside a read-only transaction
// where writes are refused too.
func TestReconcileReadOnlyRole(t *testing.T) {
	pool := readonlyPool(t)
	ctx := context.Background()

	var user string
	if err := pool.QueryRow(ctx, `SELECT current_user`).Scan(&user); err != nil {
		t.Fatalf("current_user: %v", err)
	}
	if user != "ledger_readonly" {
		t.Fatalf("connected as %q, want ledger_readonly", user)
	}
	_, err := pool.Exec(ctx, `INSERT INTO ledger.customers (full_name, email) VALUES ('ro', 'ro@example.test')`)
	if code := pgErrCode(err); code != "42501" {
		t.Fatalf("insert as readonly: SQLSTATE %q (%v), want 42501", code, err)
	}
	_, err = pool.Exec(ctx, `UPDATE ledger.accounts SET balance_minor = balance_minor`)
	if code := pgErrCode(err); code != "42501" {
		t.Fatalf("update as readonly: SQLSTATE %q (%v), want 42501", code, err)
	}

	tx, err := pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, `DELETE FROM ledger.audit_events`)
	if code := pgErrCode(err); code != "42501" && code != "25006" {
		t.Fatalf("delete in read-only transaction: SQLSTATE %q (%v)", code, err)
	}
}

// TestReconcileProjectionDrift: a projection changed without its entries is reported with the account, expected,
// observed, and delta. Nothing is written.
func TestReconcileProjectionDrift(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)
	orig := txIDOf(t, e.depositRes(c, a, "rc-proj-1", 1000))
	before := checksumOf(t, e.pool, a, orig)

	tx := ownerTxRepeatableRead(t)
	execOrFatal(t, tx, `ALTER TABLE ledger.accounts DISABLE TRIGGER USER`)
	execOrFatal(t, tx, `UPDATE ledger.accounts SET balance_minor = balance_minor + 5 WHERE id = $1`, a)
	lines := reconcileLines(t, tx)
	if err := tx.Rollback(context.Background()); err != nil {
		t.Fatalf("rollback: %v", err)
	}

	bal := findCheck(lines, "balance_sum", a.String())
	if bal == nil {
		t.Fatalf("no balance_sum line for the drifted account:\n%s", dump(lines))
	}
	if bal["expected"] != float64(1000) || bal["observed"] != float64(1005) || bal["delta"] != float64(5) {
		t.Fatalf("balance_sum line = %v, want expected 1000 observed 1005 delta 5", bal)
	}
	if findCheck(lines, "balance_last_entry", a.String()) == nil {
		t.Fatalf("no balance_last_entry line:\n%s", dump(lines))
	}
	if got := checksumOf(t, e.pool, a, orig); got != before {
		t.Fatal("database changed after reconciliation")
	}
}

// TestReconcileChainDrift: an edited balance_after is reported at that entry.
func TestReconcileChainDrift(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)
	orig := txIDOf(t, e.depositRes(c, a, "rc-chain-1", 1000))
	e.deposit(c, a, "rc-chain-2", 500)
	seq := int64(e.count(`SELECT min(seq) FROM ledger.journal_entries WHERE account_id = $1`, a))
	before := checksumOf(t, e.pool, a, orig)

	tx := ownerTxRepeatableRead(t)
	execOrFatal(t, tx, `ALTER TABLE ledger.journal_entries DISABLE TRIGGER USER`)
	execOrFatal(t, tx, `UPDATE ledger.journal_entries SET balance_after_minor = balance_after_minor + 7 WHERE seq = $1`, seq)
	lines := reconcileLines(t, tx)
	if err := tx.Rollback(context.Background()); err != nil {
		t.Fatalf("rollback: %v", err)
	}

	var found bool
	for _, l := range lines {
		if l["check"] == "chain" && l["entry_seq"] == float64(seq) && l["account_id"] == a.String() {
			found = true
			// delta is observed minus expected: the stored balance_after is 7 above the chain value.
			if l["delta"] != float64(7) {
				t.Fatalf("chain line delta = %v, want 7", l["delta"])
			}
		}
	}
	if !found {
		t.Fatalf("no chain line at seq %d:\n%s", seq, dump(lines))
	}
	if got := checksumOf(t, e.pool, a, orig); got != before {
		t.Fatal("database changed after reconciliation")
	}
}

// TestReconcileUnbalancedTransaction: an edited amount unbalances its transaction. The transaction and the global
// totals are both reported.
func TestReconcileUnbalancedTransaction(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)
	orig := txIDOf(t, e.depositRes(c, a, "rc-unbal-1", 1000))
	before := checksumOf(t, e.pool, a, orig)

	tx := ownerTxRepeatableRead(t)
	execOrFatal(t, tx, `ALTER TABLE ledger.journal_entries DISABLE TRIGGER USER`)
	execOrFatal(t, tx, `UPDATE ledger.journal_entries SET amount_minor = amount_minor + 3
	                     WHERE journal_transaction_id = $1 AND account_id = $2`, orig, a)
	lines := reconcileLines(t, tx)
	if err := tx.Rollback(context.Background()); err != nil {
		t.Fatalf("rollback: %v", err)
	}

	tb := findCheck(lines, "transaction_balance", "")
	if tb == nil || tb["transaction_id"] != orig.String() {
		t.Fatalf("no transaction_balance line for %s:\n%s", orig, dump(lines))
	}
	if findCheck(lines, "global_totals", "") == nil {
		t.Fatalf("no global_totals line:\n%s", dump(lines))
	}
	if got := checksumOf(t, e.pool, a, orig); got != before {
		t.Fatal("database changed after reconciliation")
	}
}

// TestReconcileClearingIdentityDrift: an edited clearing leg breaks the clearing identity. The line carries the
// size of the drift.
func TestReconcileClearingIdentityDrift(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)
	orig := txIDOf(t, e.depositRes(c, a, "rc-clear-1", 1000))
	before := checksumOf(t, e.pool, a, orig)

	tx := ownerTxRepeatableRead(t)
	execOrFatal(t, tx, `ALTER TABLE ledger.journal_entries DISABLE TRIGGER USER`)
	execOrFatal(t, tx, `UPDATE ledger.journal_entries SET amount_minor = amount_minor + 4
	                     WHERE journal_transaction_id = $1 AND account_id IS NULL`, orig)
	lines := reconcileLines(t, tx)
	if err := tx.Rollback(context.Background()); err != nil {
		t.Fatalf("rollback: %v", err)
	}

	ci := findCheck(lines, "clearing_identity", "")
	if ci == nil {
		t.Fatalf("no clearing_identity line:\n%s", dump(lines))
	}
	if ci["delta"] != float64(4) {
		t.Fatalf("clearing_identity delta = %v, want 4", ci["delta"])
	}
	if got := checksumOf(t, e.pool, a, orig); got != before {
		t.Fatal("database changed after reconciliation")
	}
}

// TestReconcileSessionAllowsLongScans: cmd/reconcile scans whole tables, so its session must not inherit the API's
// 5 second statement timeout. The first full Phase 6 race run failed with SQLSTATE 57014 for this reason.
func TestReconcileSessionAllowsLongScans(t *testing.T) {
	ctx := context.Background()
	var reportStatement, reportIdle string
	if err := readonlyPool(t).QueryRow(ctx, `SELECT current_setting('statement_timeout'),
	                                                current_setting('idle_in_transaction_session_timeout')`).
		Scan(&reportStatement, &reportIdle); err != nil {
		t.Fatalf("reconcile session settings: %v", err)
	}
	if reportStatement != "4min" || reportIdle != "4min" {
		t.Fatalf("reconcile session: statement_timeout=%s idle_in_transaction=%s, want 4min and 4min", reportStatement, reportIdle)
	}

	e := newEnv(t)
	var apiStatement string
	if err := e.pool.QueryRow(ctx, `SELECT current_setting('statement_timeout')`).Scan(&apiStatement); err != nil {
		t.Fatalf("api session settings: %v", err)
	}
	if apiStatement != "5s" {
		t.Fatalf("API statement_timeout = %s, want 5s (the API must keep its short timeout)", apiStatement)
	}
}
