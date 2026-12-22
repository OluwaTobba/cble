package tests

import (
	"context"
	"fmt"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"core-banking-ledger-engine/internal/service"
)

// fund credits an account through the service (no HTTP) and requires success.
func fund(t *testing.T, e *env, c, a uuid.UUID, amount int64) {
	t.Helper()
	out, _, err := e.svc.Deposit(context.Background(), c, a, "fund-"+uuid.NewString(), "NGN", amount, "", "req-fund")
	if err != nil || out.Status != "COMPLETED" {
		t.Fatalf("fund: %+v, %v", out, err)
	}
}

// TestConcurrentWithdrawalsNoOverdraft: 100 goroutines each withdraw 10 from an account holding 500.
// Exactly 50 must succeed, the balance must end at 0, and the debits must sum to 500.
func TestConcurrentWithdrawalsNoOverdraft(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)
	fund(t, e, c, a, 500)

	var completed, rejected, failed atomic.Int64
	var mu sync.Mutex
	var reasons []string
	var retries atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			key := fmt.Sprintf("cw-%d-%s", i, uuid.NewString())
			// A client treats 503 UNAVAILABLE as "outcome unknown, retry with the same key" (architecture 7). With 100
			// requests queued on one row, a slow machine can push a request past lock_timeout or statement_timeout.
			// The retry is safe because the key makes the request idempotent, and the assertions below still require
			// exactly 50 successes and no overdraft, so a retry that double-posted would fail the test.
			var out service.Outcome
			n, err := retryUnavailable(2*time.Minute, func() (callErr error) {
				out, _, callErr = e.svc.Withdraw(context.Background(), c, a, key, "NGN", 10, "", "req-cw")
				return callErr
			})
			retries.Add(int64(n))
			switch {
			case err != nil:
				failed.Add(1)
				mu.Lock()
				reasons = append(reasons, err.Error())
				mu.Unlock()
			case out.Status == "COMPLETED":
				completed.Add(1)
			case out.Status == "REJECTED" && out.ErrorCode == "LG012":
				rejected.Add(1)
			default:
				failed.Add(1)
				mu.Lock()
				reasons = append(reasons, fmt.Sprintf("outcome %+v", out))
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	if n := retries.Load(); n > 0 {
		t.Logf("%d request(s) were retried after a 503 UNAVAILABLE (slow machine or database)", n)
	}

	if failed.Load() != 0 {
		t.Fatalf("unexpected failures: %d: %v", failed.Load(), reasons)
	}
	if completed.Load() != 50 || rejected.Load() != 50 {
		t.Fatalf("completed=%d rejected=%d, want 50 and 50", completed.Load(), rejected.Load())
	}
	if got := e.balance(a); got != 0 {
		t.Fatalf("balance = %d, want 0 (no overdraft)", got)
	}
	var debits int64
	if err := e.pool.QueryRow(context.Background(), `
		SELECT coalesce(sum(amount_minor),0) FROM ledger.journal_entries
		 WHERE account_id = $1 AND direction = 'DEBIT'`, a).Scan(&debits); err != nil {
		t.Fatalf("debits: %v", err)
	}
	if debits != 500 {
		t.Fatalf("debits = %d, want 500 (the funding)", debits)
	}
}

// accountsOf returns the balance of every account in the list, read from the projection.
func sumBalances(t *testing.T, e *env, accts []uuid.UUID) int64 {
	t.Helper()
	var total int64
	for _, a := range accts {
		total += e.balance(a)
	}
	return total
}

// TestConcurrentTransfersConserveMoney: 200 goroutines transfer randomly among ten accounts.
// Money is conserved, no balance is negative, every journal transaction balances, and every projection equals
// its journal sum and its last balance_after.
func TestConcurrentTransfersConserveMoney(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	var accts []uuid.UUID
	for i := 0; i < 10; i++ {
		a := e.newAccount(c)
		fund(t, e, c, a, 1000)
		accts = append(accts, a)
	}
	const total = 10000
	if got := sumBalances(t, e, accts); got != total {
		t.Fatalf("setup total = %d", got)
	}

	var failed, retries atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 200; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r := rand.New(rand.NewPCG(uint64(i), 7))
			src := accts[r.IntN(len(accts))]
			dst := accts[r.IntN(len(accts))]
			if src == dst {
				dst = accts[(r.IntN(len(accts)-1)+1)%len(accts)]
				if dst == src {
					return
				}
			}
			key := fmt.Sprintf("ct-%d-%s", i, uuid.NewString())
			n, err := retryUnavailable(2*time.Minute, func() error {
				_, _, callErr := e.svc.Transfer(context.Background(), c, src, dst, key, "NGN", int64(1+r.IntN(300)), "", "req-ct")
				return callErr
			})
			retries.Add(int64(n))
			if err != nil {
				failed.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if n := retries.Load(); n > 0 {
		t.Logf("%d request(s) were retried after a 503 UNAVAILABLE (slow machine or database)", n)
	}
	if failed.Load() != 0 {
		t.Fatalf("transfers returned errors (not rejections): %d", failed.Load())
	}

	if got := sumBalances(t, e, accts); got != total {
		t.Fatalf("money not conserved: total %d, want %d", got, total)
	}
	for _, a := range accts {
		if b := e.balance(a); b < 0 {
			t.Fatalf("negative balance %d", b)
		}
		assertProjectionMatchesJournal(t, e, a)
	}
	// Every entry of each affected transaction counts, including clearing legs with no account.
	if n := e.count(`
		SELECT count(*) FROM (
		  SELECT e.journal_transaction_id FROM ledger.journal_entries e
		   WHERE e.journal_transaction_id IN (
		         SELECT journal_transaction_id FROM ledger.journal_entries WHERE account_id = ANY($1))
		  GROUP BY e.journal_transaction_id
		  HAVING sum(CASE WHEN e.direction='DEBIT' THEN e.amount_minor ELSE -e.amount_minor END) <> 0
		) x`, accts); n != 0 {
		t.Fatalf("%d journal transactions do not balance", n)
	}
}

// assertProjectionMatchesJournal checks that the projection equals the sum of journal entries, and that the
// last balance_after equals the projection.
func assertProjectionMatchesJournal(t *testing.T, e *env, a uuid.UUID) {
	t.Helper()
	var sum int64
	if err := e.pool.QueryRow(context.Background(), `
		SELECT coalesce(sum(CASE WHEN direction='CREDIT' THEN amount_minor ELSE -amount_minor END),0)
		  FROM ledger.journal_entries WHERE account_id = $1`, a).Scan(&sum); err != nil {
		t.Fatalf("journal sum: %v", err)
	}
	if sum != e.balance(a) {
		t.Fatalf("projection %d differs from journal sum %d", e.balance(a), sum)
	}
	var last *int64
	if err := e.pool.QueryRow(context.Background(), `
		SELECT balance_after_minor FROM ledger.journal_entries
		 WHERE account_id = $1 ORDER BY seq DESC LIMIT 1`, a).Scan(&last); err != nil {
		t.Fatalf("last balance_after: %v", err)
	}
	if last == nil || *last != e.balance(a) {
		t.Fatalf("last balance_after %v differs from projection %d", last, e.balance(a))
	}
}

// TestPerAccountOrderingClaim (architecture 6.3): for each account, seq order equals posted_at order, and
// balance_after steps by the signed amount of each entry, starting from zero.
func TestPerAccountOrderingClaim(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	var accts []uuid.UUID
	for i := 0; i < 4; i++ {
		a := e.newAccount(c)
		fund(t, e, c, a, 500)
		accts = append(accts, a)
	}
	var wg sync.WaitGroup
	for i := 0; i < 80; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r := rand.New(rand.NewPCG(uint64(i), 11))
			src := accts[r.IntN(len(accts))]
			dst := accts[(r.IntN(len(accts)-1)+1+indexOf(accts, src))%len(accts)]
			_, _, _ = e.svc.Transfer(context.Background(), c, src, dst,
				fmt.Sprintf("ord-%d-%s", i, uuid.NewString()), "NGN", int64(1+r.IntN(100)), "", "req-ord")
		}(i)
	}
	wg.Wait()

	for _, a := range accts {
		rows, err := e.pool.Query(context.Background(), `
			SELECT direction, amount_minor, balance_after_minor, posted_at
			  FROM ledger.journal_entries WHERE account_id = $1 ORDER BY seq`, a)
		if err != nil {
			t.Fatalf("rows: %v", err)
		}
		var prev int64
		var prevPosted time.Time
		for rows.Next() {
			var dir string
			var amount, after int64
			var posted time.Time
			if err := rows.Scan(&dir, &amount, &after, &posted); err != nil {
				rows.Close()
				t.Fatalf("scan: %v", err)
			}
			delta := amount
			if dir == "DEBIT" {
				delta = -amount
			}
			if prev+delta != after {
				rows.Close()
				t.Fatalf("balance_after chain broken: %d + %d != %d", prev, delta, after)
			}
			if !prevPosted.IsZero() && !posted.After(prevPosted) {
				rows.Close()
				t.Fatalf("posted_at not strictly increasing: %s after %s", posted, prevPosted)
			}
			prev, prevPosted = after, posted
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			t.Fatalf("rows err: %v", err)
		}
	}
}

func indexOf(list []uuid.UUID, v uuid.UUID) int {
	for i, x := range list {
		if x == v {
			return i
		}
	}
	return 0
}

// TestClearingIdentityHolds: the clearing account's net debit equals the sum of customer balances. The identity
// holds for the whole database, so it is checked globally.
func TestClearingIdentityHolds(t *testing.T) {
	e := newEnv(t)
	var clearingNet, customerTotal int64
	if err := e.pool.QueryRow(context.Background(), `
		SELECT coalesce(sum(CASE WHEN direction='DEBIT' THEN amount_minor ELSE -amount_minor END),0)
		  FROM ledger.journal_entries
		 WHERE ledger_account_id = (SELECT id FROM ledger.ledger_accounts WHERE is_settlement_clearing)`).Scan(&clearingNet); err != nil {
		t.Fatalf("clearing: %v", err)
	}
	if err := e.pool.QueryRow(context.Background(),
		`SELECT coalesce(sum(balance_minor),0) FROM ledger.accounts`).Scan(&customerTotal); err != nil {
		t.Fatalf("customers: %v", err)
	}
	if clearingNet != customerTotal {
		t.Fatalf("clearing net debit %d != sum of customer balances %d", clearingNet, customerTotal)
	}
}

// TestSameKeyConcurrentDeposits: 100 goroutines send one deposit with one key. Exactly one journal transaction
// is created, and every response carries its ID. The balance is credited once.
func TestSameKeyConcurrentDeposits(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)
	key := "same-dep-" + uuid.NewString()

	var mu sync.Mutex
	journals := map[uuid.UUID]int{}
	var failed atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out, _, err := e.svc.Deposit(context.Background(), c, a, key, "NGN", 250, "", "req-same")
			if err != nil || out.Status != "COMPLETED" {
				failed.Add(1)
				return
			}
			mu.Lock()
			journals[out.JournalID]++
			mu.Unlock()
		}()
	}
	wg.Wait()
	if failed.Load() != 0 {
		t.Fatalf("%d requests did not complete", failed.Load())
	}
	if len(journals) != 1 {
		t.Fatalf("distinct journal transactions = %d, want 1", len(journals))
	}
	if got := e.balance(a); got != 250 {
		t.Fatalf("balance = %d, want 250 (credited once)", got)
	}
}

// TestSameKeyConcurrentTransfers: 50 goroutines send one transfer with one key. The transfer happens once.
func TestSameKeyConcurrentTransfers(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	src := e.newAccount(c)
	dst := e.newAccount(c)
	fund(t, e, c, src, 1000)
	key := "same-tr-" + uuid.NewString()

	var mu sync.Mutex
	journals := map[uuid.UUID]bool{}
	var failed atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out, _, err := e.svc.Transfer(context.Background(), c, src, dst, key, "NGN", 100, "", "req-same-tr")
			if err != nil || out.Status != "COMPLETED" {
				failed.Add(1)
				return
			}
			mu.Lock()
			journals[out.JournalID] = true
			mu.Unlock()
		}()
	}
	wg.Wait()
	if failed.Load() != 0 || len(journals) != 1 {
		t.Fatalf("failed=%d distinct=%d, want 0 and 1", failed.Load(), len(journals))
	}
	if e.balance(src) != 900 || e.balance(dst) != 100 {
		t.Fatalf("balances src=%d dst=%d, want 900 and 100", e.balance(src), e.balance(dst))
	}
}

// TestOpposingTransfersNoDeadlockToClient: A to B and B to A, repeated 500 times each, run concurrently.
// No deadlock error may reach the client, and the total is conserved.
func TestOpposingTransfersNoDeadlockToClient(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)
	b := e.newAccount(c)
	fund(t, e, c, a, 100000)
	fund(t, e, c, b, 100000)

	var failed, retries atomic.Int64
	var wg sync.WaitGroup
	run := func(from, to uuid.UUID, tag string) {
		defer wg.Done()
		for i := 0; i < 500; i++ {
			key := fmt.Sprintf("op-%s-%d-%s", tag, i, uuid.NewString())
			// Rejections are outcomes, not errors. An error here means something other than a business rule
			// reached the client, so it counts as a failure.
			n, err := retryUnavailable(2*time.Minute, func() error {
				_, _, callErr := e.svc.Transfer(context.Background(), c, from, to, key, "NGN", 1, "", "req-op")
				return callErr
			})
			retries.Add(int64(n))
			if err != nil {
				failed.Add(1)
			}
		}
	}
	wg.Add(2)
	go run(a, b, "ab")
	go run(b, a, "ba")
	wg.Wait()
	if n := retries.Load(); n > 0 {
		t.Logf("%d request(s) were retried after a 503 UNAVAILABLE (slow machine or database)", n)
	}
	if failed.Load() != 0 {
		t.Fatalf("%d transfers returned errors to the client", failed.Load())
	}
	if got := e.balance(a) + e.balance(b); got != 200000 {
		t.Fatalf("total = %d, want 200000", got)
	}
}
