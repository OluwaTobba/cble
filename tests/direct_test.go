package tests

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/google/uuid"
)

// directSubmit calls submit_money_request as ledger_app, skipping HTTP and the service layer.
func directSubmit(e *env, actor uuid.UUID, key, kind, currency string, entries []map[string]any) ([]byte, error) {
	var raw []byte
	var entriesArg any
	if entries != nil {
		b, _ := json.Marshal(entries)
		entriesArg = string(b)
	}
	err := e.pool.QueryRow(context.Background(),
		`SELECT ledger.submit_money_request($1, $2, 'req-direct', $3, $4, NULL, NULL, NULL, $5::jsonb)`,
		actor, key, kind, currency, entriesArg).Scan(&raw)
	return raw, err
}

func leg(ledgerID uuid.UUID, account *uuid.UUID, dir string, amount int64) map[string]any {
	var acct any
	if account != nil {
		acct = account.String()
	}
	return map[string]any{"ledger_account_id": ledgerID, "account_id": acct, "direction": dir, "amount_minor": amount}
}

// TestDirectCallsCannotBypassChecks: each request below is one the API would refuse. Called directly, each must
// still be refused by the database, and no journal rows may change.
func TestDirectCallsCannotBypassChecks(t *testing.T) {
	e := newEnv(t)
	clearing := e.clearingLedger()
	c := e.newCustomer()
	a := e.newAccount(c)
	e.deposit(c, a, "direct-seed", 1000)
	frozen := e.newAccount(c)
	e.deposit(c, frozen, "direct-frozen-seed", 1000)
	setStatus(e, c, frozen, "FROZEN")

	snapshot := func() (int64, int64) {
		return e.count(`SELECT count(*) FROM ledger.journal_transactions WHERE initiated_by_customer_id = $1`, c),
			e.balance(a)
	}
	beforeTxns, beforeBal := snapshot()

	cases := []struct {
		name     string
		kind     string
		currency string
		entries  []map[string]any
		wantErr  string // SQLSTATE raised to the caller
		wantRej  string // SQLSTATE stored as REJECTED
	}{
		{"zero amount", "DEPOSIT", "NGN", []map[string]any{leg(clearing, nil, "DEBIT", 0), leg(clearing, nil, "CREDIT", 0)}, "LG032", ""},
		{"negative amount", "DEPOSIT", "NGN", []map[string]any{leg(clearing, nil, "DEBIT", -5), leg(clearing, nil, "CREDIT", -5)}, "LG032", ""},
		{"amount above max", "DEPOSIT", "NGN", []map[string]any{leg(clearing, nil, "DEBIT", 1000000000001), leg(clearing, &a, "CREDIT", 1000000000001)}, "LG032", ""},
		{"unknown currency", "DEPOSIT", "USD", []map[string]any{leg(clearing, nil, "DEBIT", 10), leg(clearing, &a, "CREDIT", 10)}, "LG014", ""},
		{"unbalanced", "DEPOSIT", "NGN", []map[string]any{leg(clearing, nil, "DEBIT", 10), leg(clearing, &a, "CREDIT", 9)}, "LG014", ""},
		{"self transfer", "TRANSFER", "NGN", []map[string]any{leg(clearing, &a, "DEBIT", 10), leg(clearing, &a, "CREDIT", 10)}, "LG014", ""},
		{"frozen account", "WITHDRAWAL", "NGN", []map[string]any{leg(clearing, &frozen, "DEBIT", 10), leg(clearing, nil, "CREDIT", 10)}, "", "LG010"},
		{"insufficient funds", "WITHDRAWAL", "NGN", []map[string]any{leg(clearing, &a, "DEBIT", 5000), leg(clearing, nil, "CREDIT", 5000)}, "", "LG012"},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := directSubmit(e, c, fmt.Sprintf("direct-%d-%s", i, uuid.NewString()), tc.kind, tc.currency, tc.entries)
			switch {
			case tc.wantErr != "":
				if code := pgErrCode(err); code != tc.wantErr {
					t.Fatalf("SQLSTATE = %q (%v), want %s", code, err, tc.wantErr)
				}
			case tc.wantRej != "":
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				var out struct {
					Status    string  `json:"status"`
					ErrorCode *string `json:"error_code"`
				}
				if err := json.Unmarshal(raw, &out); err != nil {
					t.Fatalf("decode: %v", err)
				}
				if out.Status != "REJECTED" || out.ErrorCode == nil || *out.ErrorCode != tc.wantRej {
					t.Fatalf("outcome = %s %v, want REJECTED %s", out.Status, out.ErrorCode, tc.wantRej)
				}
			}
			txns, bal := snapshot()
			if txns != beforeTxns || bal != beforeBal {
				t.Fatalf("a refused request changed the ledger: txns %d->%d balance %d->%d",
					beforeTxns, txns, beforeBal, bal)
			}
		})
	}
}

// TestNonClearingSystemAccountBlocked: an entry on a system ledger account other than the clearing account is
// refused (architecture 9.4, TRG-2). The owner creates a second system ledger account to try it. The refusal is
// stored, because it is a ledger-mapping failure.
func TestNonClearingSystemAccountBlocked(t *testing.T) {
	e := newEnv(t)
	owner := ownerConn(t)
	var sysID uuid.UUID
	if err := owner.QueryRow(context.Background(), `
		INSERT INTO ledger.ledger_accounts (code, type, normal_balance, currency, customer_owned, is_settlement_clearing)
		VALUES ($1, 'ASSET', 'DEBIT', 'NGN', false, false) RETURNING id`,
		"SYS-TEST-"+uuid.NewString()).Scan(&sysID); err != nil {
		t.Fatalf("create system account: %v", err)
	}
	c := e.newCustomer()
	a := e.newAccount(c)
	e.deposit(c, a, "sys-seed", 100)

	raw, err := directSubmit(e, c, "sys-"+uuid.NewString(), "WITHDRAWAL", "NGN", []map[string]any{
		leg(a2ledger(t, e, a), &a, "DEBIT", 10), leg(sysID, nil, "CREDIT", 10),
	})
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	var out struct {
		Status    string  `json:"status"`
		ErrorCode *string `json:"error_code"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.Status != "REJECTED" || out.ErrorCode == nil || *out.ErrorCode != "LG014" {
		t.Fatalf("outcome = %s %v, want REJECTED LG014", out.Status, out.ErrorCode)
	}
	if got := e.balance(a); got != 100 {
		t.Fatalf("balance changed: %d", got)
	}
}

// a2ledger returns the customer ledger account of an account.
func a2ledger(t *testing.T, e *env, a uuid.UUID) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := e.pool.QueryRow(context.Background(),
		`SELECT ledger_account_id FROM ledger.accounts WHERE id = $1`, a).Scan(&id); err != nil {
		t.Fatalf("ledger of account: %v", err)
	}
	return id
}
