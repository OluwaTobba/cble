package tests

import (
	"encoding/base64"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// threeDeposits returns an account owned by c with three deposits and a page-1 cursor of size 2.
func threeDeposits(t *testing.T, e *env, c uuid.UUID, key string) (uuid.UUID, string) {
	t.Helper()
	a := e.newAccount(c)
	e.deposit(c, a, key+"-1", 100)
	e.deposit(c, a, key+"-2", 200)
	e.deposit(c, a, key+"-3", 300)
	p := decodePage(t, e.get(c, pageQuery(a, "transactions", map[string]string{"limit": "2"})))
	if p.NextCursor == "" {
		t.Fatal("expected a next_cursor on page 1")
	}
	return a, p.NextCursor
}

func TestCursorWrongAccountRejected(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	_, cursor := threeDeposits(t, e, c, "cur-wrong")
	other := e.newAccount(c)

	res := e.get(c, pageQuery(other, "transactions", map[string]string{"cursor": cursor}))
	if res.Status != http.StatusBadRequest || errCodeOf(t, res) != "INVALID_CURSOR" {
		t.Fatalf("cursor for another account = %d %s, want 400 INVALID_CURSOR", res.Status, res.Body)
	}
}

func TestCursorOutOfRangeRejected(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a, cursor := threeDeposits(t, e, c, "cur-range")

	past := decodeCursorBody(t, cursor)
	past["after"] = past["t"].(float64) + 1
	res := e.get(c, pageQuery(a, "transactions", map[string]string{"cursor": makeCursor(past)}))
	if res.Status != http.StatusBadRequest || errCodeOf(t, res) != "INVALID_CURSOR" {
		t.Fatalf("after > t = %d %s, want 400 INVALID_CURSOR", res.Status, res.Body)
	}

	below := decodeCursorBody(t, cursor)
	below["f"] = below["after"].(float64) + 1
	res = e.get(c, pageQuery(a, "transactions", map[string]string{"cursor": makeCursor(below)}))
	if res.Status != http.StatusBadRequest || errCodeOf(t, res) != "INVALID_CURSOR" {
		t.Fatalf("f > after = %d %s, want 400 INVALID_CURSOR", res.Status, res.Body)
	}
}

func TestCursorOversizedOrMalformedRejected(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a, _ := threeDeposits(t, e, c, "cur-bad")

	valid := map[string]any{"v": 1, "a": a.String(), "f": 0, "t": 3, "after": 1, "as_of": time.Now().UTC().Format(time.RFC3339Nano)}
	withExtra := map[string]any{"v": 1, "a": a.String(), "f": 0, "t": 3, "after": 1, "as_of": "x", "extra": true}
	noAfter := map[string]any{"v": 1, "a": a.String(), "f": 0, "t": 3, "as_of": "x"}
	wrongVersion := map[string]any{"v": 2, "a": a.String(), "f": 0, "t": 3, "after": 1, "as_of": "x"}
	cases := map[string]string{
		"oversized":       strings.Repeat("A", 513),
		"not base64":      "%%%not-base64%%%",
		"not json":        base64.RawURLEncoding.EncodeToString([]byte("not json")),
		"trailing data":   base64.RawURLEncoding.EncodeToString([]byte(`{"v":1}{"v":1}`)),
		"unknown field":   makeCursor(withExtra),
		"missing after":   makeCursor(noAfter),
		"unknown version": makeCursor(wrongVersion),
	}
	// A cursor that is otherwise valid must still be accepted, so the rejections above are about the cursor.
	if res := e.get(c, pageQuery(a, "transactions", map[string]string{"cursor": makeCursor(valid)})); res.Status != http.StatusOK {
		t.Fatalf("control cursor = %d %s, want 200", res.Status, res.Body)
	}
	for name, cursor := range cases {
		res := e.get(c, pageQuery(a, "transactions", map[string]string{"cursor": cursor}))
		if res.Status != http.StatusBadRequest || errCodeOf(t, res) != "INVALID_CURSOR" {
			t.Fatalf("%s cursor = %d %s, want 400 INVALID_CURSOR", name, res.Status, res.Body)
		}
	}
}

func TestCursorParamsMismatchRejected(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)
	e.deposit(c, a, "cur-mm-1", 100)
	e.deposit(c, a, "cur-mm-2", 100)
	e.deposit(c, a, "cur-mm-3", 100)
	today := dateOf(time.Now())
	yesterday := dateOf(time.Now().AddDate(0, 0, -1))

	p := decodePage(t, e.get(c, pageQuery(a, "statement",
		map[string]string{"from": today, "limit": "2"})))
	if p.NextCursor == "" {
		t.Fatal("expected a next_cursor")
	}

	res := e.get(c, pageQuery(a, "statement", map[string]string{"from": yesterday, "cursor": p.NextCursor}))
	if res.Status != http.StatusBadRequest || errCodeOf(t, res) != "INVALID_CURSOR" {
		t.Fatalf("mismatched from = %d %s, want 400 INVALID_CURSOR", res.Status, res.Body)
	}
	res = e.get(c, pageQuery(a, "statement", map[string]string{"to": today, "cursor": p.NextCursor}))
	if res.Status != http.StatusBadRequest || errCodeOf(t, res) != "INVALID_CURSOR" {
		t.Fatalf("to absent from cursor = %d %s, want 400 INVALID_CURSOR", res.Status, res.Body)
	}
	// The same from as the cursor is accepted, and so is no from at all.
	if res := e.get(c, pageQuery(a, "statement", map[string]string{"from": today, "cursor": p.NextCursor})); res.Status != http.StatusOK {
		t.Fatalf("matching from = %d %s, want 200", res.Status, res.Body)
	}
	if res := e.get(c, pageQuery(a, "statement", map[string]string{"cursor": p.NextCursor})); res.Status != http.StatusOK {
		t.Fatalf("cursor alone = %d %s, want 200", res.Status, res.Body)
	}
}

// TestCursorTamperWithinOwnedAccountAccepted: editing a cursor inside the caller's own account is accepted, and
// it cannot reach another account. Changing the account field is refused.
func TestCursorTamperWithinOwnedAccountAccepted(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a, cursor := threeDeposits(t, e, c, "cur-tamper")
	other := e.newAccount(c)

	rewound := decodeCursorBody(t, cursor)
	rewound["after"] = rewound["f"]
	p := decodePage(t, e.get(c, pageQuery(a, "transactions", map[string]string{"cursor": makeCursor(rewound)})))
	if len(p.Items) != 3 {
		t.Fatalf("rewound cursor returned %d items, want 3", len(p.Items))
	}

	// A cursor naming a different account is refused on the original account's route (step 6).
	swapped := decodeCursorBody(t, cursor)
	swapped["a"] = other.String()
	res := e.get(c, pageQuery(a, "transactions", map[string]string{"cursor": makeCursor(swapped)}))
	if res.Status != http.StatusBadRequest || errCodeOf(t, res) != "INVALID_CURSOR" {
		t.Fatalf("swapped account in cursor on original route = %d %s, want 400", res.Status, res.Body)
	}
	// Naming another account the caller owns is accepted. It exposes nothing the caller does not already own.
	res = e.get(c, pageQuery(other, "transactions", map[string]string{"cursor": makeCursor(swapped)}))
	if res.Status != http.StatusOK {
		t.Fatalf("swapped to an owned account = %d %s, want 200", res.Status, res.Body)
	}
}

func TestMissingIdentityUnauthorized(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)
	res := e.call(http.MethodGet, pageQuery(a, "statement", nil), nil, "", nil)
	if res.Status != http.StatusUnauthorized || errCodeOf(t, res) != "UNAUTHENTICATED" {
		t.Fatalf("no identity = %d %s, want 401", res.Status, res.Body)
	}
	res = e.call(http.MethodGet, pageQuery(a, "transactions", nil), nil, "", nil)
	if res.Status != http.StatusUnauthorized {
		t.Fatalf("history without identity = %d, want 401", res.Status)
	}
}

// TestNonOwnerAllRoutesNotFound: every account-scoped and transaction-scoped route answers 404 to a caller who does
// not own the resource. Ownership is checked before any query parameter, so a malformed cursor or date still gets 404.
func TestNonOwnerAllRoutesNotFound(t *testing.T) {
	e := newEnv(t)
	owner := e.newCustomer()
	intruder := e.newCustomer()
	a := e.newAccount(owner)
	e.deposit(owner, a, "own-1", 1000)
	tx := txIDOf(t, e.depositRes(owner, a, "own-2", 500))

	routes := []struct {
		name   string
		method string
		path   string
		body   any
		key    string
	}{
		{"account", http.MethodGet, "/api/v1/accounts/" + a.String(), nil, ""},
		{"balance", http.MethodGet, "/api/v1/accounts/" + a.String() + "/balance", nil, ""},
		{"status", http.MethodPatch, "/api/v1/accounts/" + a.String() + "/status", map[string]any{"status": "FROZEN"}, ""},
		{"deposit", http.MethodPost, moneyPath(a, "deposits"), map[string]any{"amount_minor": 10, "currency": "NGN"}, "x-deposit"},
		{"withdrawal", http.MethodPost, moneyPath(a, "withdrawals"), map[string]any{"amount_minor": 10, "currency": "NGN"}, "x-withdraw"},
		{"statement", http.MethodGet, pageQuery(a, "statement", nil), nil, ""},
		{"history", http.MethodGet, pageQuery(a, "transactions", nil), nil, ""},
		{"statement with malformed cursor", http.MethodGet,
			pageQuery(a, "statement", map[string]string{"cursor": "%%%", "from": "bad-date"}), nil, ""},
		{"transaction detail", http.MethodGet, "/api/v1/transactions/" + tx.String(), nil, ""},
		{"reversal", http.MethodPost, "/api/v1/transactions/" + tx.String() + "/reversals",
			map[string]any{"reason": "not mine"}, "x-reverse"},
	}
	for _, r := range routes {
		res := e.call(r.method, r.path, &intruder, r.key, r.body)
		if res.Status != http.StatusNotFound {
			t.Fatalf("%s as non-owner = %d %s, want 404", r.name, res.Status, res.Body)
		}
	}
	if got := e.balance(a); got != 1500 {
		t.Fatalf("balance changed by non-owner requests: %d", got)
	}
}

// ---- transaction detail ----------------------------------------------------

func TestTransactionDetailShowsOwnLegsOnly(t *testing.T) {
	e := newEnv(t)
	x := e.newCustomer()
	y := e.newCustomer()
	z := e.newCustomer()
	a := e.newAccount(x)
	b := e.newAccount(y)
	e.deposit(x, a, "td-1", 1000)
	tr := txIDOf(t, e.transfer(x, a, b, "td-tr-1", 300))

	path := "/api/v1/transactions/" + tr.String()
	detail := e.get(x, path).JSON(t)
	entries := detail["entries"].([]any)
	if len(entries) != 2 {
		t.Fatalf("entries = %d, want 2", len(entries))
	}
	var sawOwn, sawCounterparty bool
	for _, raw := range entries {
		le := raw.(map[string]any)
		if le["direction"] == "DEBIT" {
			sawOwn = le["account_id"] == a.String() && le["balance_after_minor"] == float64(700)
		}
		if le["direction"] == "CREDIT" {
			_, hasAccount := le["account_id"]
			sawCounterparty = le["counterparty"] == true && !hasAccount
			if _, hasBalance := le["balance_after_minor"]; hasBalance {
				t.Fatal("counterparty leg exposes a balance")
			}
		}
	}
	if !sawOwn || !sawCounterparty {
		t.Fatalf("sender view wrong: %v", detail)
	}

	recipient := e.get(y, path).JSON(t)
	recEntries := recipient["entries"].([]any)
	var recCredit bool
	for _, raw := range recEntries {
		le := raw.(map[string]any)
		if le["direction"] == "CREDIT" && le["account_id"] == b.String() && le["balance_after_minor"] == float64(300) {
			recCredit = true
		}
	}
	if !recCredit {
		t.Fatalf("recipient view wrong: %v", recipient)
	}

	if res := e.get(z, path); res.Status != http.StatusNotFound {
		t.Fatalf("uninvolved caller = %d, want 404", res.Status)
	}
	if res := e.get(x, "/api/v1/transactions/"+uuid.NewString()); res.Status != http.StatusNotFound {
		t.Fatalf("unknown transaction = %d, want 404", res.Status)
	}
}

func TestTransactionDetailShowsReversalLinksAndAudit(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)
	orig := txIDOf(t, e.depositRes(c, a, "td-rl-1", 800))
	rev := txIDOf(t, e.reverse(c, orig, "td-rl-rev", "undo"))

	od := e.get(c, "/api/v1/transactions/"+orig.String()).JSON(t)
	reversed := od["reversed_by"].([]any)
	if len(reversed) != 1 || reversed[0] != rev.String() {
		t.Fatalf("original reversed_by = %v, want [%s]", reversed, rev)
	}
	audit := od["audit"].([]any)
	if len(audit) != 1 || audit[0].(map[string]any)["event_type"] != "POSTED" {
		t.Fatalf("original audit = %v", audit)
	}
	if _, leaked := od["request_id"]; leaked {
		t.Fatal("detail exposes request_id")
	}

	rd := e.get(c, "/api/v1/transactions/"+rev.String()).JSON(t)
	if rd["reversal_of"] != orig.String() || rd["kind"] != "REVERSAL" {
		t.Fatalf("reversal detail = %v", rd)
	}
	if rr := rd["reversed_by"].([]any); len(rr) != 0 {
		t.Fatalf("reversal reversed_by = %v, want empty", rr)
	}
}
