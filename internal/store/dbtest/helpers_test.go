// Package dbtest holds database-level tests. They run against a real PostgreSQL database that has been migrated
// from empty. Each test skips when its environment variable is absent. The acceptance script sets all of them.
//
//	TEST_APP_DATABASE_URL       ledger_app (what the API uses)
//	TEST_MIGRATOR_DATABASE_URL  ledger_migrator (tests SET ROLE ledger_owner for owner-level setup)
//	TEST_SUPERUSER_DATABASE_URL postgres (only for the replication-role test)
package dbtest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"core-banking-ledger-engine/internal/store"
)

func ctxFor(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func requireEnv(t *testing.T, name string) string {
	t.Helper()
	v := os.Getenv(name)
	if v == "" {
		t.Skipf("%s not set; database tests need it", name)
	}
	return v
}

// appPool connects as ledger_app with the same session settings as the API.
func appPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	ctx := ctxFor(t)
	pool, err := store.NewPool(ctx, requireEnv(t, "TEST_APP_DATABASE_URL"), 8, store.SessionOptions{})
	if err != nil {
		t.Fatalf("app pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// ownerPool connects as ledger_migrator and assumes ledger_owner on every connection.
func ownerPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	ctx := ctxFor(t)
	pool, err := store.NewPool(ctx, requireEnv(t, "TEST_MIGRATOR_DATABASE_URL"), 4,
		store.SessionOptions{Role: "ledger_owner"})
	if err != nil {
		t.Fatalf("owner pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// superConn opens one superuser connection, for the replication-role test only.
func superConn(t *testing.T) *pgx.Conn {
	t.Helper()
	ctx := ctxFor(t)
	conn, err := pgx.Connect(ctx, requireEnv(t, "TEST_SUPERUSER_DATABASE_URL"))
	if err != nil {
		t.Fatalf("superuser connect: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	return conn
}

// pgCode returns the SQLSTATE of a server error, or "" when err is not a server error.
func pgCode(err error) string {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.Code
	}
	return ""
}

// wantCode fails the test unless err carries the given SQLSTATE.
func wantCode(t *testing.T, err error, code string) {
	t.Helper()
	if got := pgCode(err); got != code {
		t.Fatalf("SQLSTATE = %q (err=%v), want %q", got, err, code)
	}
}

func newCustomer(t *testing.T, pool *pgxpool.Pool) uuid.UUID {
	t.Helper()
	ctx := ctxFor(t)
	id := uuid.New()
	email := fmt.Sprintf("cust-%s@example.test", id.String())
	_, err := pool.Exec(ctx, `INSERT INTO ledger.customers (id, full_name, email) VALUES ($1, 'Test Customer', $2)`,
		id, email)
	if err != nil {
		t.Fatalf("insert customer: %v", err)
	}
	return id
}

type account struct {
	ID       uuid.UUID
	Ledger   uuid.UUID
	Customer uuid.UUID
}

func newAccount(t *testing.T, pool *pgxpool.Pool, customer uuid.UUID) account {
	t.Helper()
	ctx := ctxFor(t)
	var raw []byte
	if err := pool.QueryRow(ctx, `SELECT ledger.create_account($1, $1, 'NGN')`, customer).Scan(&raw); err != nil {
		t.Fatalf("create_account: %v", err)
	}
	var out struct {
		AccountID string `json:"account_id"`
		LedgerID  string `json:"ledger_account_id"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("create_account result: %v", err)
	}
	return account{
		ID:       uuid.MustParse(out.AccountID),
		Ledger:   uuid.MustParse(out.LedgerID),
		Customer: customer,
	}
}

// clearingLedger returns the settlement clearing ledger account ID.
func clearingLedger(t *testing.T, pool *pgxpool.Pool) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	err := pool.QueryRow(ctxFor(t),
		`SELECT id FROM ledger.ledger_accounts WHERE is_settlement_clearing AND currency = 'NGN'`).Scan(&id)
	if err != nil {
		t.Fatalf("clearing account: %v", err)
	}
	return id
}

// entry is one leg of a posting in the JSON shape submit_money_request expects.
type entry struct {
	Ledger    uuid.UUID  `json:"ledger_account_id"`
	Account   *uuid.UUID `json:"account_id"`
	Direction string     `json:"direction"`
	Amount    int64      `json:"amount_minor"`
}

func customerLeg(a account, dir string, amount int64) entry {
	id := a.ID
	return entry{Ledger: a.Ledger, Account: &id, Direction: dir, Amount: amount}
}

func clearingLeg(clearing uuid.UUID, dir string, amount int64) entry {
	return entry{Ledger: clearing, Account: nil, Direction: dir, Amount: amount}
}

// submitResult is the jsonb returned by submit_money_request.
type submitResult struct {
	Status    string  `json:"status"`
	Replayed  bool    `json:"replayed"`
	Journal   *string `json:"journal_transaction_id"`
	ErrorCode *string `json:"error_code"`
}

// submit calls submit_money_request as the given actor. entries may be nil for reversals.
func submit(t *testing.T, pool *pgxpool.Pool, actor uuid.UUID, key, kind string,
	reversalOf *uuid.UUID, reason string, entries []entry) (submitResult, error) {
	t.Helper()
	ctx := ctxFor(t)
	var entriesJSON any
	if entries != nil {
		b, err := json.Marshal(entries)
		if err != nil {
			t.Fatalf("marshal entries: %v", err)
		}
		entriesJSON = string(b)
	}
	var currency any
	if kind != "REVERSAL" {
		currency = "NGN"
	}
	var reasonArg any
	if reason != "" {
		reasonArg = reason
	}
	var raw []byte
	err := pool.QueryRow(ctx,
		`SELECT ledger.submit_money_request($1, $2, $3, $4, $5::char(3), NULL, $6, $7, $8::jsonb)`,
		actor, key, "req-"+key, kind, currency, reversalOf, reasonArg, entriesJSON,
	).Scan(&raw)
	if err != nil {
		return submitResult{}, err
	}
	var res submitResult
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatalf("submit result %s: %v", raw, err)
	}
	return res, nil
}

// mustCompleted submits and requires COMPLETED, returning the journal ID.
func mustCompleted(t *testing.T, pool *pgxpool.Pool, actor uuid.UUID, key, kind string,
	reversalOf *uuid.UUID, reason string, entries []entry) uuid.UUID {
	t.Helper()
	res, err := submit(t, pool, actor, key, kind, reversalOf, reason, entries)
	if err != nil {
		t.Fatalf("submit %s: %v", key, err)
	}
	if res.Status != "COMPLETED" || res.Journal == nil {
		t.Fatalf("submit %s: status=%s error=%v, want COMPLETED", key, res.Status, deref(res.ErrorCode))
	}
	return uuid.MustParse(*res.Journal)
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// deposit credits an account from clearing and returns the journal ID.
func deposit(t *testing.T, pool *pgxpool.Pool, clearing uuid.UUID, a account, amount int64, key string) uuid.UUID {
	t.Helper()
	return mustCompleted(t, pool, a.Customer, key, "DEPOSIT", nil, "",
		[]entry{clearingLeg(clearing, "DEBIT", amount), customerLeg(a, "CREDIT", amount)})
}

func balanceOf(t *testing.T, pool *pgxpool.Pool, a account) int64 {
	t.Helper()
	var b int64
	if err := pool.QueryRow(ctxFor(t), `SELECT balance_minor FROM ledger.accounts WHERE id = $1`, a.ID).Scan(&b); err != nil {
		t.Fatalf("balance: %v", err)
	}
	return b
}

// count runs a SELECT count(*) and returns the value.
func count(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := pool.QueryRow(ctxFor(t), sql, args...).Scan(&n); err != nil {
		t.Fatalf("count %q: %v", sql, err)
	}
	return n
}

// ownerTx opens a transaction as ledger_owner on a dedicated connection, with the posting marker set to
// markerID. Callers commit or roll back. The connection is closed on cleanup.
func ownerTx(t *testing.T, markerID uuid.UUID) pgx.Tx {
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
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	if markerID != uuid.Nil {
		if _, err := tx.Exec(ctx, "SELECT set_config('ledger.posting_id', $1, true)", markerID.String()); err != nil {
			t.Fatalf("set marker: %v", err)
		}
	}
	return tx
}
