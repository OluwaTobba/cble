package dbtest

import (
	"fmt"
	"regexp"
	"strconv"
	"sync"
	"testing"

	"github.com/google/uuid"
)

// referenceRE is the format from migration 0010: TXN, the UTC year, and at least 10 digits from a sequence.
var referenceRE = regexp.MustCompile(`^TXN-\d{4}-(\d{10,})$`)

// TestTransactionReferencesComeFromASequence: references are drawn from a sequence, so each is greater than the one
// before. The old scheme used 32 random bits, and the Phase 6 stress test hit a collision at about 104,000 rows
// (23505 on journal_transactions_reference_key, returned to the client as a 500).
func TestTransactionReferencesComeFromASequence(t *testing.T) {
	pool := appPool(t)
	ctx := ctxFor(t)
	clearing := clearingLedger(t, pool)
	c := newCustomer(t, pool)
	a := newAccount(t, pool, c)

	var last int64
	for i := 0; i < 5; i++ {
		journal := deposit(t, pool, clearing, a, 100, fmt.Sprintf("ref-seq-%d", i))
		var ref string
		if err := pool.QueryRow(ctx, `SELECT reference FROM ledger.journal_transactions WHERE id = $1`, journal).Scan(&ref); err != nil {
			t.Fatalf("read reference: %v", err)
		}
		m := referenceRE.FindStringSubmatch(ref)
		if m == nil {
			t.Fatalf("reference %q does not match %s", ref, referenceRE)
		}
		n, err := strconv.ParseInt(m[1], 10, 64)
		if err != nil {
			t.Fatalf("reference number: %v", err)
		}
		if n <= last {
			t.Fatalf("reference %q (%d) is not greater than the previous %d", ref, n, last)
		}
		last = n
		if len(ref) < 19 {
			t.Fatalf("reference %q is shorter than 19 characters, so it could equal an old 8 character random reference", ref)
		}
	}
}

// TestConcurrentPostingsNeverShareAReference: many postings at once, each with its own reference.
func TestConcurrentPostingsNeverShareAReference(t *testing.T) {
	pool := appPool(t)
	ctx := ctxFor(t)
	clearing := clearingLedger(t, pool)

	const accounts, perAccount = 20, 10
	type acct struct {
		a account
		c uuid.UUID
	}
	var list []acct
	for i := 0; i < accounts; i++ {
		c := newCustomer(t, pool)
		list = append(list, acct{a: newAccount(t, pool, c), c: c})
	}

	var wg sync.WaitGroup
	journals := make(chan uuid.UUID, accounts*perAccount)
	errs := make(chan error, accounts*perAccount)
	for i, x := range list {
		for j := 0; j < perAccount; j++ {
			wg.Add(1)
			go func(i, j int, x acct) {
				defer wg.Done()
				res, err := submit(t, pool, x.c, fmt.Sprintf("ref-conc-%d-%d", i, j), "DEPOSIT", nil, "",
					[]entry{clearingLeg(clearing, "DEBIT", 10), customerLeg(x.a, "CREDIT", 10)})
				if err != nil {
					errs <- err
					return
				}
				if res.Status != "COMPLETED" || res.Journal == nil {
					errs <- fmt.Errorf("outcome %+v", res)
					return
				}
				journals <- uuid.MustParse(*res.Journal)
			}(i, j, x)
		}
	}
	wg.Wait()
	close(journals)
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent deposit: %v", err)
	}

	ids := make([]string, 0, accounts*perAccount)
	for j := range journals {
		ids = append(ids, j.String())
	}
	var total, distinct int
	if err := pool.QueryRow(ctx, `SELECT count(*), count(DISTINCT reference) FROM ledger.journal_transactions
	                               WHERE id = ANY($1::uuid[])`, ids).Scan(&total, &distinct); err != nil {
		t.Fatalf("count references: %v", err)
	}
	if total != accounts*perAccount || distinct != total {
		t.Fatalf("%d transactions have %d distinct references, want %d each", total, distinct, accounts*perAccount)
	}
}
