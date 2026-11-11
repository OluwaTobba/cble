package tests

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// stressAccount is an account and the customer who owns it.
type stressAccount struct{ owner, id uuid.UUID }

// stressStats is one worker's tally. Workers keep their own and the test merges them, so there is no shared counter.
type stressStats struct {
	status    map[int]int
	latencies []time.Duration
	// unexpected holds the first few responses outside the allowed set.
	unexpected []string
	// replayMismatches counts replays whose status differed from the original, or lacked the replay header.
	replayMismatches int
	replays          int
}

// TestStressMixedWorkload runs a mixed workload from many goroutines for STRESS_DURATION (for example "60s"), then
// checks the ledger. It is skipped when STRESS_DURATION is unset, so `go test ./...` stays fast. `make stress` and
// scripts\stress.ps1 set it.
//
// The workload is deposits, withdrawals, transfers (including to accounts of other customers), reversals of the
// worker's own earlier transactions, and replays of earlier requests. Most statuses are legitimate outcomes:
// 201, 422 (insufficient funds), 409 (already reversed). 503 is reported but allowed. Anything else fails the test.
//
// Afterwards: reconciliation of the whole database finds nothing, and the test accounts' balances equal the sum of
// their journal entries.
func TestStressMixedWorkload(t *testing.T) {
	raw := os.Getenv("STRESS_DURATION")
	if raw == "" {
		t.Skip("STRESS_DURATION not set")
	}
	duration, err := time.ParseDuration(raw)
	if err != nil || duration < time.Second {
		t.Fatalf("STRESS_DURATION %q must be a duration of at least 1s", raw)
	}
	e := newEnv(t)

	const (
		customers   = 8
		perCustomer = 2
		workers     = 16
		seedAmount  = 500000
	)
	var accounts []stressAccount
	for i := 0; i < customers; i++ {
		c := e.newCustomer()
		for j := 0; j < perCustomer; j++ {
			a := e.newAccount(c)
			e.deposit(c, a, "stress-seed-"+a.String(), seedAmount)
			accounts = append(accounts, stressAccount{owner: c, id: a})
		}
	}

	start := time.Now()
	deadline := start.Add(duration)
	results := make([]*stressStats, workers)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		results[w] = &stressStats{status: map[int]int{}}
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			stressWorker(e, accounts, w, deadline, results[w])
		}(w)
	}
	wg.Wait()
	elapsed := time.Since(start)

	total := &stressStats{status: map[int]int{}}
	for _, r := range results {
		for k, v := range r.status {
			total.status[k] += v
		}
		total.latencies = append(total.latencies, r.latencies...)
		total.unexpected = append(total.unexpected, r.unexpected...)
		total.replayMismatches += r.replayMismatches
		total.replays += r.replays
	}
	requests := len(total.latencies)
	sort.Slice(total.latencies, func(i, j int) bool { return total.latencies[i] < total.latencies[j] })
	pct := func(p float64) time.Duration {
		if requests == 0 {
			return 0
		}
		return total.latencies[int(float64(requests-1)*p)]
	}
	t.Logf("STRESS duration=%s workers=%d accounts=%d requests=%d rps=%.1f p50=%s p95=%s p99=%s",
		elapsed.Round(time.Millisecond), workers, len(accounts), requests, float64(requests)/elapsed.Seconds(),
		pct(0.50), pct(0.95), pct(0.99))
	t.Logf("STRESS statuses=%v replays=%d replay_mismatches=%d", total.status, total.replays, total.replayMismatches)

	if requests == 0 {
		t.Fatal("no requests ran")
	}
	if len(total.unexpected) > 0 {
		t.Fatalf("unexpected responses (first %d): %v\nserver error log:\n%s",
			len(total.unexpected), total.unexpected, e.logs.String())
	}
	if total.replayMismatches > 0 {
		t.Fatalf("%d replays differed from the original", total.replayMismatches)
	}
	if total.status[http.StatusCreated] == 0 {
		t.Fatal("no request succeeded")
	}

	checkStressInvariants(t, e, accounts)
}

// stressWorker issues random requests until the deadline.
func stressWorker(e *env, accounts []stressAccount, w int, deadline time.Time, st *stressStats) {
	rng := rand.New(rand.NewPCG(uint64(time.Now().UnixNano()), uint64(w)))
	type posted struct{ tx, owner uuid.UUID }
	var recent []posted
	type sent struct {
		method, path string
		owner        uuid.UUID
		key          string
		body         any
		status       int
	}
	var last *sent

	do := func(method, path string, owner uuid.UUID, key string, body any) (response, bool) {
		began := time.Now()
		res, err := e.send(method, path, &owner, key, body)
		st.latencies = append(st.latencies, time.Since(began))
		if err != nil {
			st.unexpected = append(st.unexpected, "transport: "+err.Error())
			return res, false
		}
		st.status[res.Status]++
		switch res.Status {
		case http.StatusCreated, http.StatusUnprocessableEntity, http.StatusConflict, http.StatusServiceUnavailable:
		default:
			if len(st.unexpected) < 5 {
				st.unexpected = append(st.unexpected, fmt.Sprintf("%s %s -> %d %s", method, path, res.Status, res.Body))
			}
		}
		return res, true
	}

	for time.Now().Before(deadline) {
		a := accounts[rng.IntN(len(accounts))]
		key := "stress-" + uuid.NewString()
		roll := rng.IntN(100)
		var s sent
		switch {
		case roll < 35:
			s = sent{http.MethodPost, moneyPath(a.id, "deposits"), a.owner, key,
				map[string]any{"amount_minor": 1 + rng.Int64N(5000), "currency": "NGN"}, 0}
		case roll < 60:
			s = sent{http.MethodPost, moneyPath(a.id, "withdrawals"), a.owner, key,
				map[string]any{"amount_minor": 1 + rng.Int64N(3000), "currency": "NGN"}, 0}
		case roll < 85:
			b := accounts[rng.IntN(len(accounts))]
			if b.id == a.id {
				continue
			}
			s = sent{http.MethodPost, "/api/v1/transfers", a.owner, key, map[string]any{
				"source_account_id": a.id, "destination_account_id": b.id,
				"amount_minor": 1 + rng.Int64N(2000), "currency": "NGN"}, 0}
		case roll < 93 && len(recent) > 0:
			p := recent[0]
			recent = recent[1:]
			s = sent{http.MethodPost, "/api/v1/transactions/" + p.tx.String() + "/reversals", p.owner, key,
				map[string]any{"reason": "stress"}, 0}
		default:
			if last == nil {
				continue
			}
			res, ok := do(last.method, last.path, last.owner, last.key, last.body)
			if !ok {
				continue
			}
			st.replays++
			if res.Status != last.status || res.Header.Get("Idempotent-Replayed") != "true" {
				st.replayMismatches++
			}
			continue
		}
		res, ok := do(s.method, s.path, s.owner, s.key, s.body)
		if !ok {
			continue
		}
		s.status = res.Status
		// Only outcomes stored under the key can be replayed: success, and business rejections (422, 409). A 503 may
		// not have committed, and nothing else is stored.
		if res.Status == http.StatusCreated || res.Status == http.StatusUnprocessableEntity || res.Status == http.StatusConflict {
			last = &s
		}
		// s.owner is the customer who made this request, which is not always the owner of the account picked above
		// (a reversal is made by the original requester).
		if res.Status == http.StatusCreated && len(recent) < 20 {
			if id, err := txIDFromBody(res.Body); err == nil {
				recent = append(recent, posted{tx: id, owner: s.owner})
			}
		}
	}
}

// txIDFromBody reads transaction.transaction_id from a money response body.
func txIDFromBody(body []byte) (uuid.UUID, error) {
	var v struct {
		Transaction struct {
			ID string `json:"transaction_id"`
		} `json:"transaction"`
	}
	if err := json.Unmarshal(body, &v); err != nil {
		return uuid.Nil, err
	}
	return uuid.Parse(v.Transaction.ID)
}

// checkStressInvariants verifies the ledger after the run.
func checkStressInvariants(t *testing.T, e *env, accounts []stressAccount) {
	t.Helper()
	ctx := context.Background()

	ids := make([]string, 0, len(accounts))
	for _, a := range accounts {
		ids = append(ids, a.id.String())
	}
	var balances, journal int64
	err := e.pool.QueryRow(ctx, `
		SELECT (SELECT coalesce(sum(balance_minor), 0) FROM ledger.accounts WHERE id = ANY($1::uuid[])),
		       (SELECT coalesce(sum(CASE direction WHEN 'CREDIT' THEN amount_minor ELSE -amount_minor END), 0)
		          FROM ledger.journal_entries WHERE account_id = ANY($1::uuid[]))`, ids).Scan(&balances, &journal)
	if err != nil {
		t.Fatalf("balance totals: %v", err)
	}
	if balances != journal {
		t.Fatalf("sum of balances %d != sum of journal entries %d", balances, journal)
	}
	var negative int64
	if err := e.pool.QueryRow(ctx, `SELECT count(*) FROM ledger.accounts WHERE id = ANY($1::uuid[]) AND balance_minor < 0`, ids).
		Scan(&negative); err != nil || negative != 0 {
		t.Fatalf("negative balances: %d (%v)", negative, err)
	}

	// The whole database must reconcile. A read-only repeatable-read transaction gives one snapshot.
	tx, err := e.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	lines := reconcileLines(t, tx)
	if len(lines) != 0 {
		t.Fatalf("reconciliation found discrepancies after the stress run:\n%s", dump(lines))
	}
}
