package tests

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"core-banking-ledger-engine/internal/ledger"
)

func moneyPath(account uuid.UUID, op string) string {
	return "/api/v1/accounts/" + account.String() + "/" + op
}

func TestDepositWithdrawTransferProjections(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)
	b := e.newAccount(c)

	e.deposit(c, a, "dep-proj-1", 500000)
	if got := e.balance(a); got != 500000 {
		t.Fatalf("after deposit = %d", got)
	}

	res := e.call(http.MethodPost, moneyPath(a, "withdrawals"), &c, "wd-proj-1",
		map[string]any{"amount_minor": 200000, "currency": "NGN"})
	if res.Status != http.StatusCreated {
		t.Fatalf("withdraw: %d %s", res.Status, res.Body)
	}
	tx := res.JSON(t)["transaction"].(map[string]any)
	if tx["balance_after_minor"].(float64) != 300000 {
		t.Fatalf("withdrawal balance_after = %v, want 300000", tx["balance_after_minor"])
	}

	res = e.call(http.MethodPost, "/api/v1/transfers", &c, "tr-proj-1", map[string]any{
		"source_account_id": a, "destination_account_id": b, "amount_minor": 100000, "currency": "NGN",
	})
	if res.Status != http.StatusCreated {
		t.Fatalf("transfer: %d %s", res.Status, res.Body)
	}
	if e.balance(a) != 200000 || e.balance(b) != 100000 {
		t.Fatalf("after transfer a=%d b=%d, want 200000 and 100000", e.balance(a), e.balance(b))
	}
}

func TestWithdrawOverBalanceStoredAndReplayed(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)
	e.deposit(c, a, "dep-ob-1", 100)

	body := map[string]any{"amount_minor": 101, "currency": "NGN"}
	first := e.call(http.MethodPost, moneyPath(a, "withdrawals"), &c, "wd-ob-1", body)
	if first.Status != http.StatusUnprocessableEntity || first.JSON(t)["error"].(map[string]any)["code"] != "INSUFFICIENT_FUNDS" {
		t.Fatalf("first = %d %s, want 422 INSUFFICIENT_FUNDS", first.Status, first.Body)
	}
	journalsBefore := e.count(`SELECT count(*) FROM ledger.journal_transactions WHERE initiated_by_customer_id = $1`, c)

	replay := e.call(http.MethodPost, moneyPath(a, "withdrawals"), &c, "wd-ob-1", body)
	if replay.Status != first.Status {
		t.Fatalf("replay status = %d, want %d", replay.Status, first.Status)
	}
	if !replayEqual(t, first.Body, replay.Body) {
		t.Fatalf("replay body differs:\n%s\n%s", first.Body, replay.Body)
	}
	if replay.Header.Get("Idempotent-Replayed") != "true" {
		t.Fatal("replay missing Idempotent-Replayed header")
	}
	if n := e.count(`SELECT count(*) FROM ledger.journal_transactions WHERE initiated_by_customer_id = $1`, c); n != journalsBefore {
		t.Fatalf("journal grew on replay")
	}
}

// TestTransientFailureStoresNothing holds the account's row lock from another session, so the posting blocks
// inside post_journal. The request context then expires, the statement is cancelled, and nothing is stored.
// After the lock is released, the same key posts exactly once.
func TestTransientFailureStoresNothing(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)
	e.deposit(c, a, "dep-tr-1", 1000)

	owner := ownerConn(t)
	ctx := context.Background()
	if _, err := owner.Exec(ctx, "BEGIN"); err != nil {
		t.Fatalf("begin: %v", err)
	}
	if _, err := owner.Exec(ctx, "SELECT 1 FROM ledger.accounts WHERE id = $1 FOR UPDATE", a); err != nil {
		t.Fatalf("lock: %v", err)
	}

	key := "wd-tr-" + uuid.NewString()
	shortCtx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	_, _, err := e.svc.Withdraw(shortCtx, c, a, key, "NGN", 100, "", "req-tr")
	if err == nil {
		t.Fatal("withdrawal should not complete while the account is locked")
	}
	// The client has given up, but pgx delivers the cancel request to the server asynchronously. Releasing the lock
	// at once races it: a statement still waiting would take the lock and commit after the client left. That is the
	// case the design answers with 503 and a retry under the same key. This test is about a statement that was
	// cancelled, so it waits until the server has dropped the waiter, by cancel or by lock_timeout (3 s).
	waitForNoLockWaiters(t, owner)
	if _, err := owner.Exec(ctx, "ROLLBACK"); err != nil {
		t.Fatalf("rollback owner lock: %v", err)
	}

	if n := e.count(`SELECT count(*) FROM ledger.idempotency_keys WHERE idempotency_key = $1`, key); n != 0 {
		t.Fatalf("key stored after a cancelled request: %d", n)
	}
	if got := e.balance(a); got != 1000 {
		t.Fatalf("balance changed by a cancelled request: %d", got)
	}

	out, _, err := e.svc.Withdraw(ctx, c, a, key, "NGN", 100, "", "req-tr-retry")
	if err != nil || out.Status != "COMPLETED" {
		t.Fatalf("retry = %+v, %v; want COMPLETED", out, err)
	}
	if got := e.balance(a); got != 900 {
		t.Fatalf("balance after retry = %d, want 900", got)
	}
}

func TestSameKeySamePayloadReplays(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)
	body := map[string]any{"amount_minor": 700, "currency": "NGN", "description": "salary"}

	first := e.call(http.MethodPost, moneyPath(a, "deposits"), &c, "dep-same-1", body)
	if first.Status != http.StatusCreated {
		t.Fatalf("first: %d %s", first.Status, first.Body)
	}
	second := e.call(http.MethodPost, moneyPath(a, "deposits"), &c, "dep-same-1", body)
	if second.Status != http.StatusCreated {
		t.Fatalf("second: %d %s", second.Status, second.Body)
	}
	if second.Header.Get("Idempotent-Replayed") != "true" {
		t.Fatal("second response lacks Idempotent-Replayed")
	}
	if first.Header.Get("X-Request-ID") == second.Header.Get("X-Request-ID") {
		t.Fatal("request IDs must differ per HTTP request")
	}
	if string(stripRequestID(t, first.Body)) != string(stripRequestID(t, second.Body)) {
		t.Fatalf("replay body differs:\n%s\n%s", first.Body, second.Body)
	}
	if got := e.balance(a); got != 700 {
		t.Fatalf("balance = %d, want 700 (credited once)", got)
	}
	if n := e.count(`SELECT count(*) FROM ledger.audit_events WHERE event_type = 'POSTED' AND actor_customer_id = $1`, c); n != 1 {
		t.Fatalf("POSTED audit events for the customer = %d, want 1 (the replay writes none)", n)
	}
}

// stripRequestID returns the body with error.request_id removed, as canonical JSON text.
func stripRequestID(t *testing.T, raw []byte) []byte {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("not JSON: %s", raw)
	}
	if e, ok := m["error"].(map[string]any); ok {
		delete(e, "request_id")
	}
	out, _ := json.Marshal(m)
	return out
}

// TestRequestIdNotInReplayEquality: an error replay carries the replay request's ID, and every other field matches.
func TestRequestIdNotInReplayEquality(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)
	body := map[string]any{"amount_minor": 5, "currency": "NGN"}
	first := e.call(http.MethodPost, moneyPath(a, "withdrawals"), &c, "wd-reqid-1", body)
	replay := e.call(http.MethodPost, moneyPath(a, "withdrawals"), &c, "wd-reqid-1", body)
	if !replayEqual(t, first.Body, replay.Body) {
		t.Fatalf("bodies differ beyond request_id:\n%s\n%s", first.Body, replay.Body)
	}
	firstID := first.JSON(t)["error"].(map[string]any)["request_id"]
	replayID := replay.JSON(t)["error"].(map[string]any)["request_id"]
	if firstID == replayID {
		t.Fatal("error.request_id must be the current request's ID, not the original's")
	}
}

func TestSameKeyDifferentPayloadRefused(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)
	e.deposit(c, a, "dep-reuse-1", 1000)

	res := e.call(http.MethodPost, moneyPath(a, "deposits"), &c, "dep-reuse-1",
		map[string]any{"amount_minor": 999, "currency": "NGN"})
	if res.Status != http.StatusUnprocessableEntity || res.JSON(t)["error"].(map[string]any)["code"] != "IDEMPOTENCY_KEY_REUSED" {
		t.Fatalf("reuse = %d %s, want 422 IDEMPOTENCY_KEY_REUSED", res.Status, res.Body)
	}
	if got := e.balance(a); got != 1000 {
		t.Fatalf("refused reuse changed balance: %d", got)
	}
}

func TestSameKeyOtherRouteRefused(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)
	e.deposit(c, a, "dep-route-1", 1000)
	res := e.call(http.MethodPost, moneyPath(a, "withdrawals"), &c, "dep-route-1",
		map[string]any{"amount_minor": 1000, "currency": "NGN"})
	if res.Status != http.StatusUnprocessableEntity || res.JSON(t)["error"].(map[string]any)["code"] != "IDEMPOTENCY_KEY_REUSED" {
		t.Fatalf("cross-route reuse = %d %s, want IDEMPOTENCY_KEY_REUSED", res.Status, res.Body)
	}
}

func TestMissingKeyRejected(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)
	res := e.call(http.MethodPost, moneyPath(a, "deposits"), &c, "", map[string]any{"amount_minor": 10, "currency": "NGN"})
	if res.Status != http.StatusBadRequest || res.JSON(t)["error"].(map[string]any)["code"] != "INVALID_IDEMPOTENCY_KEY" {
		t.Fatalf("missing key = %d %s, want 400 INVALID_IDEMPOTENCY_KEY", res.Status, res.Body)
	}
	if got := e.count(`SELECT count(*) FROM ledger.idempotency_keys WHERE customer_id = $1`, c); got != 0 {
		t.Fatalf("rows stored for a request without a key: %d", got)
	}
}

func TestSelfTransferRejected(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)
	e.deposit(c, a, "dep-self-1", 100)
	res := e.call(http.MethodPost, "/api/v1/transfers", &c, "tr-self-1", map[string]any{
		"source_account_id": a, "destination_account_id": a, "amount_minor": 10, "currency": "NGN",
	})
	if res.Status != http.StatusUnprocessableEntity || res.JSON(t)["error"].(map[string]any)["code"] != "SELF_TRANSFER_NOT_ALLOWED" {
		t.Fatalf("self transfer = %d %s", res.Status, res.Body)
	}
	if got := e.balance(a); got != 100 {
		t.Fatalf("balance changed: %d", got)
	}
}

func TestCurrencyMismatchRejected(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)
	res := e.call(http.MethodPost, moneyPath(a, "deposits"), &c, "dep-ccy-1",
		map[string]any{"amount_minor": 10, "currency": "USD"})
	if res.Status != http.StatusUnprocessableEntity || res.JSON(t)["error"].(map[string]any)["code"] != "CURRENCY_MISMATCH" {
		t.Fatalf("currency mismatch = %d %s", res.Status, res.Body)
	}
	if got := e.count(`SELECT count(*) FROM ledger.idempotency_keys WHERE customer_id = $1`, c); got != 0 {
		t.Fatalf("validation failure was stored: %d rows", got)
	}
}

// TestEachInvalidAccountStateRejected: FROZEN and CLOSED accounts refuse every money route. The refusal is stored.
func TestEachInvalidAccountStateRejected(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	other := e.newAccount(c)
	e.deposit(c, other, "dep-state-other", 50)

	for _, state := range []string{"FROZEN", "CLOSED"} {
		a := e.newAccount(c)
		e.deposit(c, a, "dep-state-"+state, 50)
		if state == "CLOSED" {
			e.withdrawTo(c, a, "wd-state-drain-"+state, 50)
		}
		res := e.call(http.MethodPatch, "/api/v1/accounts/"+a.String()+"/status", &c, "",
			map[string]any{"status": state})
		if res.Status != http.StatusOK {
			t.Fatalf("set %s: %d %s", state, res.Status, res.Body)
		}
		ops := []struct {
			name, path string
			body       map[string]any
		}{
			{"deposit", moneyPath(a, "deposits"), map[string]any{"amount_minor": 5, "currency": "NGN"}},
			{"withdraw", moneyPath(a, "withdrawals"), map[string]any{"amount_minor": 5, "currency": "NGN"}},
			{"transfer out", "/api/v1/transfers", map[string]any{"source_account_id": a, "destination_account_id": other, "amount_minor": 5, "currency": "NGN"}},
			{"transfer in", "/api/v1/transfers", map[string]any{"source_account_id": other, "destination_account_id": a, "amount_minor": 5, "currency": "NGN"}},
		}
		for _, op := range ops {
			key := fmt.Sprintf("state-%s-%s-%s", state, strings.ReplaceAll(op.name, " ", "-"), uuid.NewString())
			res := e.call(http.MethodPost, op.path, &c, key, op.body)
			if res.Status != http.StatusUnprocessableEntity || res.JSON(t)["error"].(map[string]any)["code"] != "ACCOUNT_NOT_ACTIVE" {
				t.Fatalf("%s on %s: %d %s, want 422 ACCOUNT_NOT_ACTIVE", op.name, state, res.Status, res.Body)
			}
		}
	}
}

// withdrawTo is a helper that moves funds out so a test can close an account.
func (e *env) withdrawTo(c, a uuid.UUID, key string, amount int64) {
	e.t.Helper()
	res := e.call(http.MethodPost, moneyPath(a, "withdrawals"), &c, key,
		map[string]any{"amount_minor": amount, "currency": "NGN"})
	if res.Status != http.StatusCreated {
		e.t.Fatalf("withdraw %s: %d %s", key, res.Status, res.Body)
	}
}

func TestCustomerDuplicateEmailRejected(t *testing.T) {
	e := newEnv(t)
	email := "dup-" + uuid.NewString() + "@example.test"
	body := map[string]any{"full_name": "First", "email": email}
	if res := e.call(http.MethodPost, "/api/v1/customers", nil, "", body); res.Status != http.StatusCreated {
		t.Fatalf("first: %d %s", res.Status, res.Body)
	}
	res := e.call(http.MethodPost, "/api/v1/customers", nil, "", body)
	if res.Status != http.StatusConflict || res.JSON(t)["error"].(map[string]any)["code"] != "EMAIL_EXISTS" {
		t.Fatalf("duplicate = %d %s", res.Status, res.Body)
	}
}

// TestAccountCreationNotIdempotent documents the limitation (architecture 7.1): two calls make two accounts.
func TestAccountCreationNotIdempotent(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a1 := e.newAccount(c)
	a2 := e.newAccount(c)
	if a1 == a2 {
		t.Fatal("account creation returned the same account twice")
	}
	if n := e.count(`SELECT count(*) FROM ledger.accounts WHERE customer_id = $1`, c); n != 2 {
		t.Fatalf("accounts = %d, want 2", n)
	}
}

func TestStatusChangeIdempotent(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)
	before := e.count(`SELECT count(*) FROM ledger.audit_events WHERE event_type = 'STATUS_CHANGED'`)
	for i := 0; i < 2; i++ {
		res := e.call(http.MethodPatch, "/api/v1/accounts/"+a.String()+"/status", &c, "",
			map[string]any{"status": "ACTIVE"})
		if res.Status != http.StatusOK {
			t.Fatalf("same-state change: %d %s", res.Status, res.Body)
		}
	}
	if after := e.count(`SELECT count(*) FROM ledger.audit_events WHERE event_type = 'STATUS_CHANGED'`); after != before {
		t.Fatalf("same-state change wrote an audit event")
	}
}

func TestAmountZeroRejected(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)
	res := e.call(http.MethodPost, moneyPath(a, "deposits"), &c, "dep-zero-1", map[string]any{"amount_minor": 0, "currency": "NGN"})
	if res.Status != http.StatusUnprocessableEntity || res.JSON(t)["error"].(map[string]any)["code"] != "INVALID_AMOUNT" {
		t.Fatalf("zero = %d %s", res.Status, res.Body)
	}
	if got := e.count(`SELECT count(*) FROM ledger.idempotency_keys WHERE customer_id = $1`, c); got != 0 {
		t.Fatalf("validation failure stored: %d", got)
	}
}

func TestAmountAboveMaxRejected(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)
	res := e.call(http.MethodPost, moneyPath(a, "deposits"), &c, "dep-max-1",
		map[string]any{"amount_minor": int64(1000000000001), "currency": "NGN"})
	if res.Status != http.StatusUnprocessableEntity || res.JSON(t)["error"].(map[string]any)["code"] != "INVALID_AMOUNT" {
		t.Fatalf("above max = %d %s", res.Status, res.Body)
	}
	if got := e.balance(a); got != 0 {
		t.Fatalf("balance = %d", got)
	}
}

func TestDecimalAmountRejected(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)
	res := e.call(http.MethodPost, moneyPath(a, "deposits"), &c, "dep-dec-1",
		`{"amount_minor": 5000.00, "currency": "NGN"}`)
	if res.Status != http.StatusBadRequest {
		t.Fatalf("decimal amount = %d %s, want 400", res.Status, res.Body)
	}
}

func TestUnknownFieldAndOversizeBodyRejected(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)
	res := e.call(http.MethodPost, moneyPath(a, "deposits"), &c, "dep-unk-1",
		`{"amount_minor": 5, "currency": "NGN", "sneaky": true}`)
	if res.Status != http.StatusBadRequest {
		t.Fatalf("unknown field = %d, want 400", res.Status)
	}
	big := strings.Repeat("x", 70<<10)
	res = e.call(http.MethodPost, moneyPath(a, "deposits"), &c, "dep-big-1",
		`{"amount_minor": 5, "currency": "NGN", "description": "`+big+`"}`)
	if res.Status != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize = %d, want 413", res.Status)
	}
}

func TestDepositOverBalanceMaxRejected(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)
	for i := 0; i < 10; i++ {
		e.deposit(c, a, fmt.Sprintf("dep-max-fill-%d", i), 1000000000000)
	}
	if got := e.balance(a); got != 10000000000000 {
		t.Fatalf("balance = %d, want 10^13", got)
	}
	res := e.call(http.MethodPost, moneyPath(a, "deposits"), &c, "dep-max-over",
		map[string]any{"amount_minor": 10, "currency": "NGN"})
	if res.Status != http.StatusUnprocessableEntity || res.JSON(t)["error"].(map[string]any)["code"] != "BALANCE_LIMIT_EXCEEDED" {
		t.Fatalf("over max = %d %s", res.Status, res.Body)
	}
	if got := e.balance(a); got != 10000000000000 {
		t.Fatalf("balance changed: %d", got)
	}
}

func TestTransferDestinationOverMaxRejected(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	src := e.newAccount(c)
	dst := e.newAccount(c)
	e.deposit(c, src, "dep-tmax-src", 1000)
	for i := 0; i < 10; i++ {
		e.deposit(c, dst, fmt.Sprintf("dep-tmax-fill-%d", i), 1000000000000)
	}
	res := e.call(http.MethodPost, "/api/v1/transfers", &c, "tr-tmax-1", map[string]any{
		"source_account_id": src, "destination_account_id": dst, "amount_minor": 5, "currency": "NGN",
	})
	if res.Status != http.StatusUnprocessableEntity || res.JSON(t)["error"].(map[string]any)["code"] != "BALANCE_LIMIT_EXCEEDED" {
		t.Fatalf("transfer over max = %d %s", res.Status, res.Body)
	}
	if got := e.balance(src); got != 1000 {
		t.Fatalf("source changed: %d", got)
	}
}

// TestStatusTransitionParity drives every pair of states through the database function and requires the same
// answer as the Go transition table (internal/ledger/status.go). A same-state request is a no-op, not a transition.
func TestStatusTransitionParity(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	states := []ledger.Status{ledger.StatusActive, ledger.StatusFrozen, ledger.StatusClosed}
	for _, from := range states {
		for _, to := range states {
			from, to := from, to
			t.Run(string(from)+"->"+string(to), func(t *testing.T) {
				a := e.newAccount(c)
				drive(e, c, a, string(from))
				res := e.call(http.MethodPatch, "/api/v1/accounts/"+a.String()+"/status", &c, "",
					map[string]any{"status": string(to)})
				if from == to {
					if res.Status != http.StatusOK {
						t.Fatalf("same-state %s: %d %s, want 200", from, res.Status, res.Body)
					}
					return
				}
				want := ledger.CanTransition(from, to)
				switch {
				case want && res.Status != http.StatusOK:
					t.Fatalf("%s->%s allowed by Go but refused by database: %d %s", from, to, res.Status, res.Body)
				case !want && res.Status != http.StatusConflict:
					t.Fatalf("%s->%s refused by Go but database answered %d %s", from, to, res.Status, res.Body)
				}
			})
		}
	}
}

// drive moves a fresh ACTIVE account into the given state through the API.
func drive(e *env, c, a uuid.UUID, state string) {
	e.t.Helper()
	switch state {
	case "ACTIVE":
	case "FROZEN":
		setStatus(e, c, a, "FROZEN")
	case "CLOSED":
		setStatus(e, c, a, "CLOSED")
	}
}

func setStatus(e *env, c, a uuid.UUID, to string) {
	e.t.Helper()
	res := e.call(http.MethodPatch, "/api/v1/accounts/"+a.String()+"/status", &c, "", map[string]any{"status": to})
	if res.Status != http.StatusOK {
		e.t.Fatalf("drive to %s: %d %s", to, res.Status, res.Body)
	}
}

// TestEntryCountOverMaxRejected: submit_money_request refuses eleven entries before the key lookup (LG031).
// The refusal is not stored, so the key remains unused.
func TestEntryCountOverMaxRejected(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	clearing := e.clearingLedger()
	entries := make([]map[string]any, 0, 11)
	for i := 0; i < 11; i++ {
		entries = append(entries, map[string]any{"ledger_account_id": clearing, "account_id": nil,
			"direction": "DEBIT", "amount_minor": 1})
	}
	key := "count-over-" + uuid.NewString()
	raw := mustJSON(t, entries)
	var out []byte
	err := e.pool.QueryRow(context.Background(),
		`SELECT ledger.submit_money_request($1, $2, 'req-count', 'DEPOSIT', 'NGN', NULL, NULL, NULL, $3::jsonb)`,
		c, key, string(raw)).Scan(&out)
	if err == nil {
		t.Fatalf("eleven entries were accepted: %s", out)
	}
	if code := pgErrCode(err); code != "LG031" {
		t.Fatalf("SQLSTATE = %q (%v), want LG031", code, err)
	}
	if n := e.count(`SELECT count(*) FROM ledger.idempotency_keys WHERE idempotency_key = $1`, key); n != 0 {
		t.Fatalf("validation failure was stored: %d", n)
	}
}

// clearingLedger returns the settlement clearing ledger account.
func (e *env) clearingLedger() uuid.UUID {
	e.t.Helper()
	var id uuid.UUID
	if err := e.pool.QueryRow(context.Background(),
		`SELECT id FROM ledger.ledger_accounts WHERE is_settlement_clearing AND currency = 'NGN'`).Scan(&id); err != nil {
		e.t.Fatalf("clearing: %v", err)
	}
	return id
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return raw
}
