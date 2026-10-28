package tests

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
)

// checkRunning verifies that each item's balance_after follows from the opening balance and the signed amounts,
// and that the last running balance equals the closing balance.
func checkRunning(t *testing.T, p pageBody) {
	t.Helper()
	bal := p.Opening
	for i, it := range p.Items {
		if it.Direction == "CREDIT" {
			bal += it.AmountMinor
		} else {
			bal -= it.AmountMinor
		}
		if it.BalanceAfter != bal {
			t.Fatalf("item %d balance_after = %d, want running %d", i, it.BalanceAfter, bal)
		}
	}
	if len(p.Items) > 0 && bal != p.Closing {
		t.Fatalf("running balance %d does not reach closing %d", bal, p.Closing)
	}
}

// itemIDs returns the transaction IDs of a page in order.
func itemIDs(p pageBody) []string {
	ids := make([]string, 0, len(p.Items))
	for _, it := range p.Items {
		ids = append(ids, it.TransactionID)
	}
	return ids
}

// TestOpeningAndClosingBalances checks running balances, closing balance, and the opening balance
// for a window that starts after every entry (opening equals the balance at f).
func TestOpeningAndClosingBalances(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)
	e.deposit(c, a, "st-open-1", 1000)
	e.deposit(c, a, "st-open-2", 500)
	if res := e.withdraw(c, a, "st-open-3", 300); res.Status != http.StatusCreated {
		t.Fatalf("withdraw: %d %s", res.Status, res.Body)
	}

	all := decodePage(t, e.get(c, pageQuery(a, "statement", nil)))
	if len(all.Items) != 3 || all.Opening != 0 || all.Closing != 1200 {
		t.Fatalf("statement = %d items, opening %d, closing %d; want 3, 0, 1200", len(all.Items), all.Opening, all.Closing)
	}
	checkRunning(t, all)
	if all.NextCursor != "" {
		t.Fatal("single page must not carry next_cursor")
	}

	tomorrow := dateOf(time.Now().Add(24 * time.Hour))
	after := decodePage(t, e.get(c, pageQuery(a, "statement", map[string]string{"from": tomorrow})))
	if len(after.Items) != 0 || after.Opening != 1200 || after.Closing != 1200 {
		t.Fatalf("window after all entries: %d items, opening %d, closing %d; want 0, 1200, 1200",
			len(after.Items), after.Opening, after.Closing)
	}
}

// boundaryDay returns the UTC date of a deposit's posting, and the dates either side of it.
func boundaryDay(t *testing.T, e *env, c, a uuid.UUID) (day, prev, next string) {
	t.Helper()
	ts := postedAtOf(t, e.depositRes(c, a, "st-bound-"+uuid.NewString(), 700))
	return dateOf(ts), dateOf(ts.AddDate(0, 0, -1)), dateOf(ts.AddDate(0, 0, 1))
}

// TestBoundaryInclusiveUTCEndOfDay: an entry posted on day D is in to=D and not in from=D+1 (architecture 12.2).
func TestBoundaryInclusiveUTCEndOfDay(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)
	day, _, next := boundaryDay(t, e, c, a)

	in := decodePage(t, e.get(c, pageQuery(a, "statement", map[string]string{"to": day})))
	if len(in.Items) != 1 {
		t.Fatalf("to=%s returned %d items, want 1", day, len(in.Items))
	}
	out := decodePage(t, e.get(c, pageQuery(a, "statement", map[string]string{"from": next})))
	if len(out.Items) != 0 {
		t.Fatalf("from=%s returned %d items, want 0", next, len(out.Items))
	}
}

// TestBoundaryInclusiveUTCStartOfDay: an entry posted on day D is in from=D and not in to=D-1.
func TestBoundaryInclusiveUTCStartOfDay(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)
	day, prev, _ := boundaryDay(t, e, c, a)

	in := decodePage(t, e.get(c, pageQuery(a, "statement", map[string]string{"from": day})))
	if len(in.Items) != 1 {
		t.Fatalf("from=%s returned %d items, want 1", day, len(in.Items))
	}
	out := decodePage(t, e.get(c, pageQuery(a, "statement", map[string]string{"to": prev})))
	if len(out.Items) != 0 {
		t.Fatalf("to=%s returned %d items, want 0", prev, len(out.Items))
	}
}

// TestSingleDayRange: from = to returns exactly the entries of that UTC day.
func TestSingleDayRange(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)
	day, _, _ := boundaryDay(t, e, c, a)
	e.deposit(c, a, "st-single-2", 300)

	p := decodePage(t, e.get(c, pageQuery(a, "statement",
		map[string]string{"from": day, "to": day})))
	if len(p.Items) != 2 {
		t.Fatalf("single day %s returned %d items, want 2", day, len(p.Items))
	}
	checkRunning(t, p)
}

func TestInvalidDateRange(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)

	res := e.get(c, pageQuery(a, "statement", map[string]string{"from": "2026-03-11", "to": "2026-03-10"}))
	if res.Status != http.StatusUnprocessableEntity || errCodeOf(t, res) != "INVALID_DATE_RANGE" {
		t.Fatalf("from > to = %d %s, want 422 INVALID_DATE_RANGE", res.Status, res.Body)
	}
	for _, bad := range []string{"2026-02-30", "2026-3-1", "03-01-2026", "2026-03-01T00:00:00Z"} {
		res := e.get(c, pageQuery(a, "transactions", map[string]string{"from": bad}))
		if res.Status != http.StatusBadRequest || errCodeOf(t, res) != "INVALID_DATE" {
			t.Fatalf("from=%s = %d %s, want 400 INVALID_DATE", bad, res.Status, res.Body)
		}
	}
}

func TestInvalidLimitRejected(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)
	for _, bad := range []string{"0", "201", "-1", "ten", "1.5"} {
		res := e.get(c, pageQuery(a, "transactions", map[string]string{"limit": bad}))
		if res.Status != http.StatusBadRequest || errCodeOf(t, res) != "INVALID_LIMIT" {
			t.Fatalf("limit=%s = %d %s, want 400 INVALID_LIMIT", bad, res.Status, res.Body)
		}
	}
}

func TestEmptyAccountStatement(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)

	p := decodePage(t, e.get(c, pageQuery(a, "statement", nil)))
	if len(p.Items) != 0 || p.Opening != 0 || p.Closing != 0 || p.NextCursor != "" {
		t.Fatalf("empty statement = %+v", p)
	}
}

func TestEmptyDateRangeInActiveAccount(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)
	e.deposit(c, a, "st-empty-1", 1000)
	e.deposit(c, a, "st-empty-2", 500)

	p := decodePage(t, e.get(c, pageQuery(a, "statement",
		map[string]string{"from": "2099-01-01", "to": "2099-01-01"})))
	if len(p.Items) != 0 || p.Opening != 1500 || p.Closing != 1500 {
		t.Fatalf("empty range = %d items, opening %d, closing %d; want 0, 1500, 1500",
			len(p.Items), p.Opening, p.Closing)
	}
}

func TestRangeBeforeFirstEntry(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)
	e.deposit(c, a, "st-before-1", 1000)

	p := decodePage(t, e.get(c, pageQuery(a, "statement", map[string]string{"to": "2000-01-01"})))
	if len(p.Items) != 0 || p.Opening != 0 || p.Closing != 0 {
		t.Fatalf("range before first entry = %d items, opening %d, closing %d; want 0, 0, 0",
			len(p.Items), p.Opening, p.Closing)
	}
}

// TestSnapshotAcrossRequests: a series fixed by its first page does not see later postings. A new first request
// does.
func TestSnapshotAcrossRequests(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)
	e.deposit(c, a, "snap-1", 100)
	e.deposit(c, a, "snap-2", 200)
	e.deposit(c, a, "snap-3", 300)

	page1 := decodePage(t, e.get(c, pageQuery(a, "statement", map[string]string{"limit": "2"})))
	if len(page1.Items) != 2 || page1.NextCursor == "" || page1.Closing != 600 {
		t.Fatalf("page 1 = %d items, next %q, closing %d", len(page1.Items), page1.NextCursor, page1.Closing)
	}

	for i := 0; i < 50; i++ {
		e.deposit(c, a, fmt.Sprintf("snap-new-%d", i), 10)
	}

	page2 := decodePage(t, e.get(c, pageQuery(a, "statement",
		map[string]string{"limit": "2", "cursor": page1.NextCursor})))
	if len(page2.Items) != 1 || page2.NextCursor != "" {
		t.Fatalf("page 2 = %d items, next %q; want 1 item and no next", len(page2.Items), page2.NextCursor)
	}
	if page2.Closing != page1.Closing || page2.Opening != 0 {
		t.Fatalf("page 2 closing %d opening %d; want %d and 0", page2.Closing, page2.Opening, page1.Closing)
	}

	fresh := decodePage(t, e.get(c, pageQuery(a, "statement", map[string]string{"limit": "200"})))
	if len(fresh.Items) != 53 || fresh.Closing != 1100 {
		t.Fatalf("fresh series = %d items, closing %d; want 53 and 1100", len(fresh.Items), fresh.Closing)
	}
	checkRunning(t, fresh)
}

// TestUnionOfPagesEqualsSnapshot: paging through a series yields every entry once, in order, and matches a single
// page of the same series.
func TestUnionOfPagesEqualsSnapshot(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)
	for i := 0; i < 7; i++ {
		e.deposit(c, a, fmt.Sprintf("union-%d", i), int64(100+i))
	}

	whole := decodePage(t, e.get(c, pageQuery(a, "transactions", map[string]string{"limit": "200"})))
	var got []string
	cursor := ""
	for pages := 0; pages < 10; pages++ {
		p := decodePage(t, e.get(c, pageQuery(a, "transactions",
			map[string]string{"limit": "3", "cursor": cursor})))
		got = append(got, itemIDs(p)...)
		if p.NextCursor == "" {
			break
		}
		cursor = p.NextCursor
	}
	want := itemIDs(whole)
	if len(want) != 7 || len(got) != len(want) {
		t.Fatalf("paged %d items, single page %d; want 7 each", len(got), len(want))
	}
	seen := map[string]bool{}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("item %d differs: paged %s, snapshot %s", i, got[i], want[i])
		}
		if seen[got[i]] {
			t.Fatalf("duplicate item %s", got[i])
		}
		seen[got[i]] = true
	}
}

// TestInFlightTransferInvisible: a transfer that is not yet committed is invisible to statements on either leg.
// Series started before the commit keep excluding it. A new series includes it.
func TestInFlightTransferInvisible(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)
	b := e.newAccount(c)
	e.deposit(c, a, "if-1", 1000)
	e.deposit(c, a, "if-2", 1000)
	e.deposit(c, a, "if-3", 1000)

	page1 := decodePage(t, e.get(c, pageQuery(a, "statement", map[string]string{"limit": "2"})))

	tx := e.transferInFlight(t, c, a, b, "tr-inflight-1", 100)
	ctx := context.Background()

	series := decodePage(t, e.get(c, pageQuery(a, "statement", nil)))
	if len(series.Items) != 3 || series.Closing != 3000 {
		t.Fatalf("while in flight: source has %d items, closing %d; want 3 and 3000", len(series.Items), series.Closing)
	}
	other := decodePage(t, e.get(c, pageQuery(b, "statement", nil)))
	if len(other.Items) != 0 || other.Closing != 0 {
		t.Fatalf("while in flight: destination has %d items; want 0", len(other.Items))
	}

	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}

	page2 := decodePage(t, e.get(c, pageQuery(a, "statement",
		map[string]string{"limit": "2", "cursor": page1.NextCursor})))
	if len(page2.Items) != 1 || page2.Closing != 3000 {
		t.Fatalf("old series after commit = %d items, closing %d; want 1 and 3000", len(page2.Items), page2.Closing)
	}

	fresh := decodePage(t, e.get(c, pageQuery(a, "statement", nil)))
	if len(fresh.Items) != 4 || fresh.Closing != 2900 {
		t.Fatalf("new series = %d items, closing %d; want 4 and 2900", len(fresh.Items), fresh.Closing)
	}
	checkRunning(t, fresh)
	dst := decodePage(t, e.get(c, pageQuery(b, "statement", nil)))
	if len(dst.Items) != 1 || dst.Closing != 100 {
		t.Fatalf("destination after commit = %d items, closing %d; want 1 and 100", len(dst.Items), dst.Closing)
	}
}

// TestRollbackAfterSequenceAllocation: a posting that draws sequence values and then rolls back leaves no rows.
// Statements count committed entries only, and the running balances stay consistent. The test does not assume
// contiguous seq values.
func TestRollbackAfterSequenceAllocation(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)
	b := e.newAccount(c)
	e.deposit(c, a, "rb-1", 1000)
	e.deposit(c, a, "rb-2", 1000)

	tx := e.transferInFlight(t, c, a, b, "tr-rollback-1", 250)
	if err := tx.Rollback(context.Background()); err != nil {
		t.Fatalf("rollback: %v", err)
	}

	p := decodePage(t, e.get(c, pageQuery(a, "statement", nil)))
	if len(p.Items) != 2 || p.Closing != 2000 {
		t.Fatalf("after rollback = %d items, closing %d; want 2 and 2000", len(p.Items), p.Closing)
	}
	checkRunning(t, p)
	if n := e.count(`SELECT count(*) FROM ledger.journal_entries WHERE account_id = $1`, a); n != 2 {
		t.Fatalf("entries for account = %d, want 2", n)
	}
	if got := e.balance(b); got != 0 {
		t.Fatalf("destination balance after rollback = %d, want 0", got)
	}
}
