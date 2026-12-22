package tests

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"core-banking-ledger-engine/internal/reconcile"
	"core-banking-ledger-engine/internal/service"
	"core-banking-ledger-engine/internal/store"
)

// send is call without a testing.T, for use from goroutines. Errors are returned, never fatal.
func (e *env) send(method, path string, customer *uuid.UUID, key string, body any) (response, error) {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return response{}, err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, e.srv.URL+path, reader)
	if err != nil {
		return response{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if customer != nil {
		req.Header.Set("X-Customer-ID", customer.String())
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return response{}, err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		return response{}, err
	}
	return response{Status: res.StatusCode, Header: res.Header, Body: raw}, nil
}

func (e *env) transfer(c, src, dst uuid.UUID, key string, amount int64) response {
	e.t.Helper()
	return e.call(http.MethodPost, "/api/v1/transfers", &c, key, map[string]any{
		"source_account_id": src, "destination_account_id": dst, "amount_minor": amount, "currency": "NGN",
	})
}

func (e *env) withdraw(c, a uuid.UUID, key string, amount int64) response {
	e.t.Helper()
	return e.call(http.MethodPost, moneyPath(a, "withdrawals"), &c, key,
		map[string]any{"amount_minor": amount, "currency": "NGN"})
}

func (e *env) reverse(c, tx uuid.UUID, key, reason string) response {
	e.t.Helper()
	return e.call(http.MethodPost, "/api/v1/transactions/"+tx.String()+"/reversals", &c, key,
		map[string]any{"reason": reason})
}

func (e *env) setStatus(c, a uuid.UUID, status string) response {
	e.t.Helper()
	return e.call(http.MethodPatch, "/api/v1/accounts/"+a.String()+"/status", &c, "",
		map[string]any{"status": status})
}

// get issues a GET as customer c.
func (e *env) get(c uuid.UUID, path string) response {
	e.t.Helper()
	return e.call(http.MethodGet, path, &c, "", nil)
}

// txIDOf reads transaction_id from a 201 money response.
func txIDOf(t *testing.T, res response) uuid.UUID {
	t.Helper()
	if res.Status != http.StatusCreated {
		t.Fatalf("money response = %d %s, want 201", res.Status, res.Body)
	}
	j := res.JSON(t)["transaction"].(map[string]any)
	return uuid.MustParse(j["transaction_id"].(string))
}

// postedAtOf reads posted_at from a 201 money response.
func postedAtOf(t *testing.T, res response) time.Time {
	t.Helper()
	j := res.JSON(t)["transaction"].(map[string]any)
	ts, err := time.Parse(time.RFC3339Nano, j["posted_at"].(string))
	if err != nil {
		t.Fatalf("posted_at: %v", err)
	}
	return ts.UTC()
}

// errCodeOf returns error.code from an error body, or "".
func errCodeOf(t *testing.T, res response) string {
	t.Helper()
	e, ok := res.JSON(t)["error"].(map[string]any)
	if !ok {
		return ""
	}
	code, _ := e["code"].(string)
	return code
}

// dateOf returns the UTC calendar date of a time as YYYY-MM-DD.
func dateOf(ts time.Time) string {
	return ts.UTC().Format(time.DateOnly)
}

// pageBody is the decoded form of a statement or history page.
type pageBody struct {
	Opening    int64  `json:"opening_balance_minor"`
	Closing    int64  `json:"closing_balance_minor"`
	AsOf       string `json:"as_of"`
	NextCursor string `json:"next_cursor"`
	Items      []struct {
		TransactionID string    `json:"transaction_id"`
		Reference     string    `json:"reference"`
		Kind          string    `json:"kind"`
		Direction     string    `json:"direction"`
		AmountMinor   int64     `json:"amount_minor"`
		PostedAt      time.Time `json:"posted_at"`
		BalanceAfter  int64     `json:"balance_after_minor"`
	} `json:"items"`
}

// decodePage requires 200 and decodes a statement or history page.
func decodePage(t *testing.T, res response) pageBody {
	t.Helper()
	if res.Status != http.StatusOK {
		t.Fatalf("page = %d %s, want 200", res.Status, res.Body)
	}
	var p pageBody
	if err := json.Unmarshal(res.Body, &p); err != nil {
		t.Fatalf("decode page: %v", err)
	}
	return p
}

// pageQuery builds a path with optional query parameters. Empty values are omitted.
func pageQuery(account uuid.UUID, route string, params map[string]string) string {
	path := "/api/v1/accounts/" + account.String() + "/" + route
	var parts []string
	for _, k := range []string{"from", "to", "limit", "cursor"} {
		if v, ok := params[k]; ok && v != "" {
			parts = append(parts, k+"="+url.QueryEscape(v))
		}
	}
	if len(parts) > 0 {
		path += "?" + strings.Join(parts, "&")
	}
	return path
}

// makeCursor encodes an arbitrary cursor body, for tests that build invalid or edited cursors.
func makeCursor(v map[string]any) string {
	raw, _ := json.Marshal(v)
	return base64.RawURLEncoding.EncodeToString(raw)
}

// decodeCursorBody reads the JSON inside a cursor the server issued, so a test can edit it.
func decodeCursorBody(t *testing.T, cursor string) map[string]any {
	t.Helper()
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		t.Fatalf("cursor is not base64url: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("cursor is not JSON: %v", err)
	}
	return m
}

// transferInFlight runs submit_money_request for a transfer inside an open transaction and returns that
// transaction. The caller commits or rolls it back. The posting's row locks and sequence values are real.
func (e *env) transferInFlight(t *testing.T, c, src, dst uuid.UUID, key string, amount int64) pgx.Tx {
	t.Helper()
	ctx := context.Background()
	srcLedger := e.ledgerOf(src)
	dstLedger := e.ledgerOf(dst)
	entries := []map[string]any{
		{"ledger_account_id": srcLedger, "account_id": src, "direction": "DEBIT", "amount_minor": amount},
		{"ledger_account_id": dstLedger, "account_id": dst, "direction": "CREDIT", "amount_minor": amount},
	}
	raw, err := json.Marshal(entries)
	if err != nil {
		t.Fatalf("marshal entries: %v", err)
	}
	conn, err := e.pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	t.Cleanup(conn.Release)
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	var out []byte
	err = tx.QueryRow(ctx,
		`SELECT ledger.submit_money_request($1, $2, $3, 'TRANSFER', 'NGN', NULL, NULL, NULL, $4::jsonb)`,
		c, key, "req-inflight", raw).Scan(&out)
	if err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("in-flight transfer: %v", err)
	}
	if !strings.Contains(string(out), `"COMPLETED"`) {
		_ = tx.Rollback(ctx)
		t.Fatalf("in-flight transfer outcome = %s", out)
	}
	return tx
}

// ledgerOf returns the customer ledger account behind an account.
func (e *env) ledgerOf(account uuid.UUID) uuid.UUID {
	e.t.Helper()
	var id uuid.UUID
	if err := e.pool.QueryRow(context.Background(),
		`SELECT ledger_account_id FROM ledger.accounts WHERE id = $1`, account).Scan(&id); err != nil {
		e.t.Fatalf("ledger account: %v", err)
	}
	return id
}

// queryRower is satisfied by *pgxpool.Pool and pgx.Conn.
type queryRower interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// checksumOf hashes the rows that a test may change: one account, its entries, and the given transactions with
// their entries and audit events. Rows outside this scope may change under concurrent tests and are not compared.
func checksumOf(t *testing.T, q queryRower, account uuid.UUID, txs ...uuid.UUID) string {
	t.Helper()
	ids := make([]string, 0, len(txs))
	for _, id := range txs {
		ids = append(ids, id.String())
	}
	const sql = `
		SELECT md5(
		  (SELECT coalesce(string_agg(a::text, '|' ORDER BY a.id), '') FROM ledger.accounts a WHERE a.id = $1) || '#' ||
		  (SELECT coalesce(string_agg(e::text, '|' ORDER BY e.seq), '') FROM ledger.journal_entries e
		    WHERE e.account_id = $1 OR e.journal_transaction_id = ANY($2::uuid[])) || '#' ||
		  (SELECT coalesce(string_agg(j::text, '|' ORDER BY j.id), '') FROM ledger.journal_transactions j
		    WHERE j.id = ANY($2::uuid[])) || '#' ||
		  (SELECT coalesce(string_agg(v::text, '|' ORDER BY v.seq), '') FROM ledger.audit_events v
		    WHERE v.journal_transaction_id = ANY($2::uuid[]))
		)`
	var sum string
	if err := q.QueryRow(context.Background(), sql, account, ids).Scan(&sum); err != nil {
		t.Fatalf("checksum: %v", err)
	}
	return sum
}

// txChecksum hashes one transaction's header, entries, and audit events. Nothing else. A reversal of the
// transaction must leave this value unchanged.
func txChecksum(t *testing.T, q queryRower, tx uuid.UUID) string {
	t.Helper()
	const sql = `
		SELECT md5(
		  (SELECT coalesce(string_agg(j::text, '|'), '') FROM ledger.journal_transactions j WHERE j.id = $1) || '#' ||
		  (SELECT coalesce(string_agg(e::text, '|' ORDER BY e.seq), '') FROM ledger.journal_entries e
		    WHERE e.journal_transaction_id = $1) || '#' ||
		  (SELECT coalesce(string_agg(v::text, '|' ORDER BY v.seq), '') FROM ledger.audit_events v
		    WHERE v.journal_transaction_id = $1)
		)`
	var sum string
	if err := q.QueryRow(context.Background(), sql, tx).Scan(&sum); err != nil {
		t.Fatalf("tx checksum: %v", err)
	}
	return sum
}

// readonlyPool connects as ledger_readonly, the role cmd/reconcile uses. It skips when the variable is unset.
func readonlyPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	url := os.Getenv("TEST_READONLY_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_READONLY_DATABASE_URL not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	pool, err := store.NewPool(ctx, url, 4, store.ReportingSession())
	if err != nil {
		t.Fatalf("readonly pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// ownerTxRepeatableRead opens a repeatable-read transaction as ledger_owner. The test rolls it back, so nothing it
// does to the tables is ever committed.
func ownerTxRepeatableRead(t *testing.T) pgx.Tx {
	t.Helper()
	conn := ownerConn(t)
	tx, err := conn.BeginTx(context.Background(), pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		t.Fatalf("begin owner tx: %v", err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	return tx
}

// execOrFatal runs a statement in tx and requires success.
func execOrFatal(t *testing.T, tx pgx.Tx, sql string, args ...any) {
	t.Helper()
	if _, err := tx.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("exec %q: %v", sql, err)
	}
}

// reconcileLines runs cmd/reconcile's checks inside tx and returns the parsed discrepancy lines.
func reconcileLines(t *testing.T, tx pgx.Tx) []map[string]any {
	t.Helper()
	var buf bytes.Buffer
	if _, err := reconcile.Run(context.Background(), tx, &buf); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("output line is not JSON: %q", line)
		}
		out = append(out, m)
	}
	return out
}

// findCheck returns the first line with the given check name and account (empty account matches any).
func findCheck(lines []map[string]any, check string, account string) map[string]any {
	for _, l := range lines {
		if l["check"] != check {
			continue
		}
		if account != "" {
			if acct, _ := l["account_id"].(string); acct != account {
				continue
			}
		}
		return l
	}
	return nil
}

// dump renders discrepancy lines for failure messages.
func dump(lines []map[string]any) string {
	var b strings.Builder
	for _, l := range lines {
		raw, _ := json.Marshal(l)
		fmt.Fprintln(&b, string(raw))
	}
	return b.String()
}

// envOrSkip returns an environment variable or skips the test when it is unset.
func envOrSkip(t *testing.T, name string) string {
	t.Helper()
	v := os.Getenv(name)
	if v == "" {
		t.Skipf("%s not set", name)
	}
	return v
}

// waitForNoLockWaiters blocks until no session in this database is waiting for a lock that it has not been granted.
// Call it while a test holds a lock that a request is queued behind, to be sure the server has finished with that
// request before the lock is released. A waiter leaves when its statement is cancelled or when lock_timeout fires, so
// the wait is bounded; the test fails if a waiter is still there after 8 seconds.
func waitForNoLockWaiters(t *testing.T, q queryRower) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for {
		var waiting int
		err := q.QueryRow(context.Background(), `
			SELECT count(*) FROM pg_locks
			 WHERE NOT granted
			   AND (database IS NULL OR database = (SELECT oid FROM pg_database WHERE datname = current_database()))`).
			Scan(&waiting)
		if err != nil {
			t.Fatalf("lock waiters: %v", err)
		}
		if waiting == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d session(s) still waiting for a lock after 8s", waiting)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// retryUnavailable runs f until it succeeds, fails with something other than 503 UNAVAILABLE, or d has passed. It
// models a client that retries a timed-out request with the same Idempotency-Key, which the design makes safe
// (architecture 7). It deliberately does not retry CONTENTION, which means deadlock retries were exhausted: a test that
// asserts no deadlock reaches the client must still see that. It returns the number of retries and the last error.
func retryUnavailable(d time.Duration, f func() error) (int, error) {
	deadline := time.Now().Add(d)
	retries := 0
	for {
		err := f()
		var se *service.Error
		if err == nil || !errors.As(err, &se) || se.Code != "UNAVAILABLE" || time.Now().After(deadline) {
			return retries, err
		}
		retries++
		time.Sleep(50 * time.Millisecond)
	}
}
