package tests

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"testing"

	"github.com/google/uuid"
)

// depositRes posts a deposit and returns the raw response, so the caller can read the transaction ID.
func (e *env) depositRes(c, a uuid.UUID, key string, amount int64) response {
	e.t.Helper()
	return e.call(http.MethodPost, moneyPath(a, "deposits"), &c, key,
		map[string]any{"amount_minor": amount, "currency": "NGN"})
}

func TestReverseDepositNothingMoved(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)
	orig := txIDOf(t, e.depositRes(c, a, "dep-rv-1", 5000))

	res := e.reverse(c, orig, "rev-rv-1", "customer changed mind")
	if res.Status != http.StatusCreated {
		t.Fatalf("reverse = %d %s, want 201", res.Status, res.Body)
	}
	j := res.JSON(t)["transaction"].(map[string]any)
	if j["kind"] != "REVERSAL" || j["reversal_of"] != orig.String() {
		t.Fatalf("reversal header = %v", j)
	}
	if got := e.balance(a); got != 0 {
		t.Fatalf("balance after reversing a deposit = %d, want 0", got)
	}
}

func TestReverseDepositAfterWithdrawalRefused(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)
	orig := txIDOf(t, e.depositRes(c, a, "dep-rv-2", 5000))
	if res := e.withdraw(c, a, "wd-rv-2", 4000); res.Status != http.StatusCreated {
		t.Fatalf("withdraw: %d %s", res.Status, res.Body)
	}

	res := e.reverse(c, orig, "rev-rv-2", "too late")
	if res.Status != http.StatusUnprocessableEntity || errCodeOf(t, res) != "INSUFFICIENT_FUNDS" {
		t.Fatalf("reverse = %d %s, want 422 INSUFFICIENT_FUNDS", res.Status, res.Body)
	}
	if n := e.count(`SELECT count(*) FROM ledger.journal_transactions WHERE reversal_of_id = $1`, orig); n != 0 {
		t.Fatalf("reversal rows = %d, want 0", n)
	}
	if got := e.balance(a); got != 1000 {
		t.Fatalf("balance = %d, want 1000", got)
	}
	replay := e.reverse(c, orig, "rev-rv-2", "too late")
	if replay.Status != res.Status || replay.Header.Get("Idempotent-Replayed") != "true" ||
		!replayEqual(t, res.Body, replay.Body) {
		t.Fatalf("stored rejection did not replay: %d %s", replay.Status, replay.Body)
	}
}

func TestReverseWithdrawalAllowed(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)
	e.deposit(c, a, "dep-rv-3", 5000)
	orig := txIDOf(t, e.withdraw(c, a, "wd-rv-3", 2000))
	if got := e.balance(a); got != 3000 {
		t.Fatalf("balance after withdrawal = %d, want 3000", got)
	}

	if res := e.reverse(c, orig, "rev-rv-3", "withdrawal not received"); res.Status != http.StatusCreated {
		t.Fatalf("reverse = %d %s, want 201", res.Status, res.Body)
	}
	if got := e.balance(a); got != 5000 {
		t.Fatalf("balance after reversing withdrawal = %d, want 5000", got)
	}
}

func TestReverseTransferAfterDestinationSpentRefused(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)
	b := e.newAccount(c)
	e.deposit(c, a, "dep-rv-4", 5000)
	orig := txIDOf(t, e.transfer(c, a, b, "tr-rv-4", 5000))
	if res := e.withdraw(c, b, "wd-rv-4", 5000); res.Status != http.StatusCreated {
		t.Fatalf("destination spend: %d %s", res.Status, res.Body)
	}

	res := e.reverse(c, orig, "rev-rv-4", "undo transfer")
	if res.Status != http.StatusUnprocessableEntity || errCodeOf(t, res) != "INSUFFICIENT_FUNDS" {
		t.Fatalf("reverse = %d %s, want 422 INSUFFICIENT_FUNDS", res.Status, res.Body)
	}
	if e.balance(a) != 0 || e.balance(b) != 0 {
		t.Fatalf("balances moved on a refused reversal: a=%d b=%d", e.balance(a), e.balance(b))
	}
}

func TestReverseTransferDestinationHoldsFunds(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)
	b := e.newAccount(c)
	e.deposit(c, a, "dep-rv-5a", 10000)
	e.deposit(c, b, "dep-rv-5b", 3000)
	orig := txIDOf(t, e.transfer(c, a, b, "tr-rv-5", 5000))
	if e.balance(a) != 5000 || e.balance(b) != 8000 {
		t.Fatalf("after transfer a=%d b=%d, want 5000 and 8000", e.balance(a), e.balance(b))
	}

	if res := e.reverse(c, orig, "rev-rv-5", "undo transfer"); res.Status != http.StatusCreated {
		t.Fatalf("reverse = %d %s, want 201", res.Status, res.Body)
	}
	if e.balance(a) != 10000 || e.balance(b) != 3000 {
		t.Fatalf("after reversal a=%d b=%d, want 10000 and 3000", e.balance(a), e.balance(b))
	}
}

func TestReverseTransferAfterSourceClosedRefused(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)
	b := e.newAccount(c)
	e.deposit(c, a, "dep-rv-6", 5000)
	orig := txIDOf(t, e.transfer(c, a, b, "tr-rv-6", 5000))
	if res := e.setStatus(c, a, "CLOSED"); res.Status != http.StatusOK {
		t.Fatalf("close source: %d %s", res.Status, res.Body)
	}

	res := e.reverse(c, orig, "rev-rv-6", "undo transfer")
	if res.Status != http.StatusUnprocessableEntity || errCodeOf(t, res) != "ACCOUNT_NOT_ACTIVE" {
		t.Fatalf("reverse = %d %s, want 422 ACCOUNT_NOT_ACTIVE", res.Status, res.Body)
	}
}

func TestReverseOnFrozenAccountRefused(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)
	orig := txIDOf(t, e.depositRes(c, a, "dep-rv-7", 5000))
	if res := e.setStatus(c, a, "FROZEN"); res.Status != http.StatusOK {
		t.Fatalf("freeze: %d %s", res.Status, res.Body)
	}

	frozen := e.reverse(c, orig, "rev-rv-7a", "while frozen")
	if frozen.Status != http.StatusUnprocessableEntity || errCodeOf(t, frozen) != "ACCOUNT_NOT_ACTIVE" {
		t.Fatalf("reverse while frozen = %d %s, want 422 ACCOUNT_NOT_ACTIVE", frozen.Status, frozen.Body)
	}
	if res := e.setStatus(c, a, "ACTIVE"); res.Status != http.StatusOK {
		t.Fatalf("unfreeze: %d %s", res.Status, res.Body)
	}
	if res := e.reverse(c, orig, "rev-rv-7b", "after unfreeze"); res.Status != http.StatusCreated {
		t.Fatalf("reverse after unfreeze = %d %s, want 201", res.Status, res.Body)
	}
	if got := e.balance(a); got != 0 {
		t.Fatalf("balance = %d, want 0", got)
	}
	// The first key stays stored as REJECTED. A later success under a new key does not change it.
	replay := e.reverse(c, orig, "rev-rv-7a", "while frozen")
	if replay.Status != http.StatusUnprocessableEntity || replay.Header.Get("Idempotent-Replayed") != "true" {
		t.Fatalf("first key replay = %d, want stored 422", replay.Status)
	}
}

func TestReverseOfReversalRefused(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)
	orig := txIDOf(t, e.depositRes(c, a, "dep-rv-8", 5000))
	rev := txIDOf(t, e.reverse(c, orig, "rev-rv-8a", "first"))

	res := e.reverse(c, rev, "rev-rv-8b", "reverse the reversal")
	if res.Status != http.StatusConflict || errCodeOf(t, res) != "NOT_REVERSIBLE" {
		t.Fatalf("reverse of reversal = %d %s, want 409 NOT_REVERSIBLE", res.Status, res.Body)
	}
}

// TestReverseOverBalanceMaxRefused fills the account to BALANCE_MAX, sends 10^12 to a second account, refills the
// first, and reverses the transfer. The credit back would exceed BALANCE_MAX, so it is refused (architecture 9.5).
func TestReverseOverBalanceMaxRefused(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)
	b := e.newAccount(c)
	const amountMax = 1000000000000
	for i := 0; i < 10; i++ {
		e.deposit(c, a, fmt.Sprintf("dep-rv-9-%d", i), amountMax)
	}
	orig := txIDOf(t, e.transfer(c, a, b, "tr-rv-9", amountMax))
	e.deposit(c, a, "dep-rv-9-refill", amountMax)
	if e.balance(a) != 10000000000000 {
		t.Fatalf("source balance = %d, want BALANCE_MAX", e.balance(a))
	}

	res := e.reverse(c, orig, "rev-rv-9", "over the limit")
	if res.Status != http.StatusUnprocessableEntity || errCodeOf(t, res) != "BALANCE_LIMIT_EXCEEDED" {
		t.Fatalf("reverse = %d %s, want 422 BALANCE_LIMIT_EXCEEDED", res.Status, res.Body)
	}
	if n := e.count(`SELECT count(*) FROM ledger.journal_transactions WHERE reversal_of_id = $1`, orig); n != 0 {
		t.Fatalf("reversal rows = %d, want 0", n)
	}
}

// TestConcurrentReversalsDifferentKeys: 20 different keys race to reverse one original. One completes. Each
// other is stored as REJECTED ALREADY_REVERSED (LG013).
func TestConcurrentReversalsDifferentKeys(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)
	orig := txIDOf(t, e.depositRes(c, a, "dep-rv-10", 5000))

	const n = 20
	statuses := make([]int, n)
	codes := make([]string, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			res, err := e.send(http.MethodPost, "/api/v1/transactions/"+orig.String()+"/reversals", &c,
				fmt.Sprintf("rev-race-%d", i), map[string]any{"reason": "race"})
			errs[i] = err
			statuses[i] = res.Status
			codes[i] = ""
			if res.Status != http.StatusCreated {
				codes[i] = codeFromBody(res.Body)
			}
		}(i)
	}
	wg.Wait()

	completed, rejected := 0, 0
	for i := 0; i < n; i++ {
		if errs[i] != nil {
			t.Fatalf("request %d: %v", i, errs[i])
		}
		switch statuses[i] {
		case http.StatusCreated:
			completed++
		case http.StatusConflict:
			if codes[i] != "ALREADY_REVERSED" {
				t.Fatalf("request %d code = %q, want ALREADY_REVERSED", i, codes[i])
			}
			rejected++
		default:
			t.Fatalf("request %d status = %d", i, statuses[i])
		}
	}
	if completed != 1 || rejected != n-1 {
		t.Fatalf("completed=%d rejected=%d, want 1 and %d", completed, rejected, n-1)
	}
	if got := e.count(`SELECT count(*) FROM ledger.journal_transactions WHERE reversal_of_id = $1`, orig); got != 1 {
		t.Fatalf("reversal rows = %d, want 1", got)
	}
	if got := e.balance(a); got != 0 {
		t.Fatalf("balance = %d, want 0", got)
	}
}

// TestConcurrentReversalsSameKey: 20 requests share one key. One reversal is written. The rest replay it.
func TestConcurrentReversalsSameKey(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)
	orig := txIDOf(t, e.depositRes(c, a, "dep-rv-11", 5000))

	const n = 20
	statuses := make([]int, n)
	replayed := make([]bool, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			res, err := e.send(http.MethodPost, "/api/v1/transactions/"+orig.String()+"/reversals", &c,
				"rev-same-key", map[string]any{"reason": "same key"})
			errs[i] = err
			statuses[i] = res.Status
			replayed[i] = res.Header.Get("Idempotent-Replayed") == "true"
		}(i)
	}
	wg.Wait()

	replays := 0
	for i := 0; i < n; i++ {
		if errs[i] != nil {
			t.Fatalf("request %d: %v", i, errs[i])
		}
		if statuses[i] != http.StatusCreated {
			t.Fatalf("request %d status = %d, want 201", i, statuses[i])
		}
		if replayed[i] {
			replays++
		}
	}
	if replays != n-1 {
		t.Fatalf("replays = %d, want %d", replays, n-1)
	}
	if got := e.count(`SELECT count(*) FROM ledger.journal_transactions WHERE reversal_of_id = $1`, orig); got != 1 {
		t.Fatalf("reversal rows = %d, want 1", got)
	}
	if got := e.count(`SELECT count(*) FROM ledger.audit_events WHERE journal_transaction_id = $1 AND event_type = 'POSTED'`,
		orig); got != 1 {
		t.Fatalf("POSTED audit events for original = %d, want 1", got)
	}
}

// TestOriginalRowsUnchanged: the original's header, entries, and audit events are byte-identical before and after a
// completed reversal and after a refused one.
func TestOriginalRowsUnchanged(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)
	orig := txIDOf(t, e.depositRes(c, a, "dep-rv-12", 5000))
	before := txChecksum(t, e.pool, orig)

	if res := e.reverse(c, orig, "rev-rv-12a", "first"); res.Status != http.StatusCreated {
		t.Fatalf("reverse: %d %s", res.Status, res.Body)
	}
	if got := txChecksum(t, e.pool, orig); got != before {
		t.Fatal("original rows changed by a completed reversal")
	}
	if e.reverse(c, orig, "rev-rv-12b", "second").Status == http.StatusCreated {
		t.Fatal("second reversal must not complete")
	}
	if got := txChecksum(t, e.pool, orig); got != before {
		t.Fatal("original rows changed after a refused reversal")
	}
}

// codeFromBody returns error.code from raw JSON bytes, or "" when absent.
func codeFromBody(body []byte) string {
	var v struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &v)
	return v.Error.Code
}
