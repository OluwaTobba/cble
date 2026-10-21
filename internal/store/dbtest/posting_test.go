package dbtest

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/google/uuid"
)

// TestAuthorizationInFunction calls post_journal directly as the table owner, with an actor who does not own
// the debited account. The function must refuse with LG015 even without the HTTP or service layers.
func TestAuthorizationInFunction(t *testing.T) {
	pool := appPool(t)
	clearing := clearingLedger(t, pool)
	owner := newCustomer(t, pool)
	intruder := newCustomer(t, pool)
	a := newAccount(t, pool, owner)
	deposit(t, pool, clearing, a, 1000, "authz-seed")

	entries, _ := json.Marshal([]entry{customerLeg(a, "DEBIT", 10), clearingLeg(clearing, "CREDIT", 10)})
	conn := ownerConnWithMarker(t, uuid.Nil)
	_, err := conn.Exec(ctxFor(t),
		`SELECT ledger.post_journal($1, $2, 'WITHDRAWAL', 'NGN', NULL, $3, NULL, NULL, NULL, $4::jsonb)`,
		uuid.New(), "TXN-AUTHZ-"+uuid.NewString(), intruder, string(entries))
	wantCode(t, err, "LG015")

	if got := balanceOf(t, pool, a); got != 1000 {
		t.Fatalf("balance changed by a refused posting: %d", got)
	}
}

// TestPostJournalDuplicateIdWritesNothing calls post_journal with the ID of an existing transaction.
// The header insert must refuse with a primary key violation, and the existing entries must not change.
func TestPostJournalDuplicateIdWritesNothing(t *testing.T) {
	pool := appPool(t)
	clearing := clearingLedger(t, pool)
	c := newCustomer(t, pool)
	a := newAccount(t, pool, c)
	journal := deposit(t, pool, clearing, a, 300, "dup-id")
	before := count(t, pool, `SELECT count(*) FROM ledger.journal_entries WHERE journal_transaction_id = $1`, journal)

	entries, _ := json.Marshal([]entry{customerLeg(a, "CREDIT", 50), clearingLeg(clearing, "DEBIT", 50)})
	conn := ownerConnWithMarker(t, uuid.Nil)
	_, err := conn.Exec(ctxFor(t),
		`SELECT ledger.post_journal($1, $2, 'DEPOSIT', 'NGN', NULL, $3, NULL, NULL, NULL, $4::jsonb)`,
		journal, "TXN-DUP-"+uuid.NewString(), c, string(entries))
	wantCode(t, err, "23505")

	if after := count(t, pool, `SELECT count(*) FROM ledger.journal_entries WHERE journal_transaction_id = $1`, journal); after != before {
		t.Fatalf("entries changed: before %d after %d", before, after)
	}
	if got := balanceOf(t, pool, a); got != 300 {
		t.Fatalf("balance changed: %d", got)
	}
}

// TestInsufficientFundsWritesNothing: a withdrawal beyond the balance is stored as REJECTED LG012, and the
// journal and projection do not change.
func TestInsufficientFundsWritesNothing(t *testing.T) {
	pool := appPool(t)
	clearing := clearingLedger(t, pool)
	c := newCustomer(t, pool)
	a := newAccount(t, pool, c)
	deposit(t, pool, clearing, a, 100, "funds-seed")
	journalsBefore := count(t, pool, `SELECT count(*) FROM ledger.journal_transactions WHERE initiated_by_customer_id = $1`, c)

	res, err := submit(t, pool, c, "funds-over", "WITHDRAWAL", nil, "", []entry{
		customerLeg(a, "DEBIT", 101), clearingLeg(clearing, "CREDIT", 101),
	})
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	if res.Status != "REJECTED" || deref(res.ErrorCode) != "LG012" {
		t.Fatalf("status=%s code=%s, want REJECTED LG012", res.Status, deref(res.ErrorCode))
	}
	if n := count(t, pool, `SELECT count(*) FROM ledger.journal_transactions WHERE initiated_by_customer_id = $1`, c); n != journalsBefore {
		t.Fatalf("journal grew on a rejection: %d -> %d", journalsBefore, n)
	}
	if got := balanceOf(t, pool, a); got != 100 {
		t.Fatalf("balance = %d, want 100", got)
	}
}

// TestFrozenAccountRejectsPosting: a frozen account refuses deposits with REJECTED LG010 (architecture 10).
func TestFrozenAccountRejectsPosting(t *testing.T) {
	pool := appPool(t)
	clearing := clearingLedger(t, pool)
	c := newCustomer(t, pool)
	a := newAccount(t, pool, c)
	ctx := ctxFor(t)
	if _, err := pool.Exec(ctx, `SELECT ledger.change_account_status($1, $2, 'FROZEN', 'freeze-1')`, c, a.ID); err != nil {
		t.Fatalf("freeze: %v", err)
	}
	res, err := submit(t, pool, c, "frozen-dep", "DEPOSIT", nil, "", []entry{
		clearingLeg(clearing, "DEBIT", 10), customerLeg(a, "CREDIT", 10),
	})
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	if res.Status != "REJECTED" || deref(res.ErrorCode) != "LG010" {
		t.Fatalf("status=%s code=%s, want REJECTED LG010", res.Status, deref(res.ErrorCode))
	}
	if _, err := pool.Exec(ctx, `SELECT ledger.change_account_status($1, $2, 'ACTIVE', 'thaw-1')`, c, a.ID); err != nil {
		t.Fatalf("thaw: %v", err)
	}
}

// TestReversalRules: a deposit reversal completes once. Reversing it again under a new key is REJECTED LG013.
// Reversing the reversal is REJECTED LG016.
func TestReversalRules(t *testing.T) {
	pool := appPool(t)
	clearing := clearingLedger(t, pool)
	c := newCustomer(t, pool)
	a := newAccount(t, pool, c)
	original := deposit(t, pool, clearing, a, 500, "rev-orig")

	reversal := mustCompleted(t, pool, c, "rev-1", "REVERSAL", &original, "customer request", nil)
	if got := balanceOf(t, pool, a); got != 0 {
		t.Fatalf("balance after reversal = %d, want 0", got)
	}

	again, err := submit(t, pool, c, "rev-2", "REVERSAL", &original, "again", nil)
	if err != nil {
		t.Fatalf("second reversal submit: %v", err)
	}
	if again.Status != "REJECTED" || deref(again.ErrorCode) != "LG013" {
		t.Fatalf("second reversal = %s %s, want REJECTED LG013", again.Status, deref(again.ErrorCode))
	}

	ofReversal, err := submit(t, pool, c, "rev-of-rev", "REVERSAL", &reversal, "reverse the reversal", nil)
	if err != nil {
		t.Fatalf("reversal of reversal submit: %v", err)
	}
	if ofReversal.Status != "REJECTED" || deref(ofReversal.ErrorCode) != "LG016" {
		t.Fatalf("reversal of reversal = %s %s, want REJECTED LG016", ofReversal.Status, deref(ofReversal.ErrorCode))
	}
}

// TestUnauthorizedPostingAttempts runs as ledger_app against submit_money_request with an actor who does not
// own the accounts. Each refusal is stored as REJECTED LG015 and writes no journal rows. Controls succeed.
func TestUnauthorizedPostingAttempts(t *testing.T) {
	pool := appPool(t)
	clearing := clearingLedger(t, pool)
	x := newCustomer(t, pool)
	y := newCustomer(t, pool)
	ax := newAccount(t, pool, x)
	ay := newAccount(t, pool, y)
	deposit(t, pool, clearing, ax, 1000, "auth-seed-x")
	deposit(t, pool, clearing, ay, 1000, "auth-seed-y")

	refused := []struct {
		name    string
		actor   uuid.UUID
		kind    string
		entries []entry
	}{
		{"withdrawal from X's account by Y", y, "WITHDRAWAL",
			[]entry{customerLeg(ax, "DEBIT", 10), clearingLeg(clearing, "CREDIT", 10)}},
		{"deposit into X's account by Y", y, "DEPOSIT",
			[]entry{clearingLeg(clearing, "DEBIT", 10), customerLeg(ax, "CREDIT", 10)}},
		{"transfer whose source is X's account, by Y", y, "TRANSFER",
			[]entry{customerLeg(ax, "DEBIT", 10), customerLeg(ay, "CREDIT", 10)}},
	}
	for i, tc := range refused {
		t.Run(tc.name, func(t *testing.T) {
			before := balanceOf(t, pool, ax) + balanceOf(t, pool, ay)
			res, err := submit(t, pool, tc.actor, fmt.Sprintf("unauth-%d", i), tc.kind, nil, "", tc.entries)
			if err != nil {
				t.Fatalf("submit: %v", err)
			}
			if res.Status != "REJECTED" || deref(res.ErrorCode) != "LG015" {
				t.Fatalf("status=%s code=%s, want REJECTED LG015", res.Status, deref(res.ErrorCode))
			}
			if after := balanceOf(t, pool, ax) + balanceOf(t, pool, ay); after != before {
				t.Fatalf("balances moved on a refused posting: %d -> %d", before, after)
			}
		})
	}

	t.Run("control: correct actor succeeds", func(t *testing.T) {
		mustCompleted(t, pool, x, "auth-ok-x", "WITHDRAWAL", nil, "",
			[]entry{customerLeg(ax, "DEBIT", 10), clearingLeg(clearing, "CREDIT", 10)})
	})
	t.Run("control: transfer from X to Y by X succeeds", func(t *testing.T) {
		mustCompleted(t, pool, x, "auth-ok-xy", "TRANSFER", nil, "",
			[]entry{customerLeg(ax, "DEBIT", 10), customerLeg(ay, "CREDIT", 10)})
	})
}

// TestCreateAccountRequiresCaller: an account may only be created for the caller (architecture 8.2).
func TestCreateAccountRequiresCaller(t *testing.T) {
	pool := appPool(t)
	x := newCustomer(t, pool)
	y := newCustomer(t, pool)
	_, err := pool.Exec(ctxFor(t), `SELECT ledger.create_account($1, $2, 'NGN')`, x, y)
	wantCode(t, err, "LG015")
}
