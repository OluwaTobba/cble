package tests

import (
	"context"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

var (
	uuidInLabel   = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)
	numberInLabel = regexp.MustCompile(`^-?[0-9]+(\.[0-9]+)?$`)
	labelPair     = regexp.MustCompile(`(\w+)="([^"]*)"`)
)

// scrape returns the /metrics exposition of the test server.
func (e *env) scrape() string {
	e.t.Helper()
	res := e.call(http.MethodGet, "/metrics", nil, "", nil)
	if res.Status != http.StatusOK {
		e.t.Fatalf("/metrics = %d", res.Status)
	}
	return string(res.Body)
}

// metricValue returns the value of the first sample of name whose labels include every wanted pair, or -1.
func metricValue(t *testing.T, exposition, name string, want map[string]string) float64 {
	t.Helper()
	for _, line := range strings.Split(exposition, "\n") {
		if !strings.HasPrefix(line, name+"{") && !strings.HasPrefix(line, name+" ") {
			continue
		}
		have := map[string]string{}
		for _, m := range labelPair.FindAllStringSubmatch(line, -1) {
			have[m[1]] = m[2]
		}
		match := true
		for k, v := range want {
			if have[k] != v {
				match = false
			}
		}
		if !match {
			continue
		}
		fields := strings.Fields(line)
		v, err := strconv.ParseFloat(fields[len(fields)-1], 64)
		if err != nil {
			t.Fatalf("bad sample %q", line)
		}
		return v
	}
	return -1
}

// TestMetricsFromRealTraffic drives every money outcome through the real service and checks the counters, then
// checks that no label carries an identifier or amount (architecture 14).
func TestMetricsFromRealTraffic(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)

	dep := e.depositRes(c, a, "m-dep-1", 1000) // new COMPLETED deposit
	orig := txIDOf(t, dep)
	e.depositRes(c, a, "m-dep-1", 1000) // replay
	e.call(http.MethodPost, moneyPath(a, "deposits"), &c, "m-dep-1",
		map[string]any{"amount_minor": 999, "currency": "NGN"}) // key reused with a different payload
	e.withdraw(c, a, "m-wd-1", 5000) // REJECTED LG012
	e.reverse(c, orig, "m-rev-1", "metrics test")

	body := e.scrape()
	check := func(name string, labels map[string]string, want float64) {
		t.Helper()
		if got := metricValue(t, body, name, labels); got != want {
			t.Fatalf("%s%v = %v, want %v\n%s", name, labels, got, want, body)
		}
	}
	check("ledger_posting_outcomes_total", map[string]string{"kind": "DEPOSIT", "outcome": "COMPLETED", "code": "none"}, 1)
	check("ledger_posting_outcomes_total", map[string]string{"kind": "WITHDRAWAL", "outcome": "REJECTED", "code": "LG012"}, 1)
	check("ledger_posting_outcomes_total", map[string]string{"kind": "REVERSAL", "outcome": "COMPLETED", "code": "none"}, 1)
	check("ledger_idempotency_outcomes_total", map[string]string{"outcome": "replayed"}, 1)
	check("ledger_idempotency_outcomes_total", map[string]string{"outcome": "key_reused"}, 1)
	check("ledger_idempotency_outcomes_total", map[string]string{"outcome": "new"}, 3)
	if got := metricValue(t, body, "ledger_http_request_duration_seconds_count",
		map[string]string{"route": "POST /api/v1/accounts/{account_id}/deposits", "status_class": "2xx"}); got != 2 {
		t.Fatalf("deposit latency samples = %v, want 2 (new and replay both return 201)", got)
	}
	if got := metricValue(t, body, "ledger_db_pool_max_connections", nil); got != 16 {
		t.Fatalf("pool max = %v, want 16", got)
	}

	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, "#") || !strings.Contains(line, "{") {
			continue
		}
		for _, m := range labelPair.FindAllStringSubmatch(line, -1) {
			if m[1] == "le" || m[1] == "quantile" {
				continue
			}
			if uuidInLabel.MatchString(m[2]) || numberInLabel.MatchString(m[2]) {
				t.Fatalf("label %s=%q looks like an identifier or amount:\n%s", m[1], m[2], line)
			}
		}
	}
	if strings.Contains(body, a.String()) || strings.Contains(body, orig.String()) || strings.Contains(body, c.String()) {
		t.Fatal("metrics output contains an account, transaction, or customer ID")
	}
}

// TestBackendTerminatedMidCallStoresNothing kills the database backend of a money request while it waits inside the
// posting function. The client gets 503, nothing is stored, and a retry with the same key posts exactly once.
func TestBackendTerminatedMidCallStoresNothing(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)
	e.deposit(c, a, "kill-dep", 1000)

	superURL := envOrSkip(t, "TEST_SUPERUSER_DATABASE_URL")
	ctx := context.Background()
	super, err := pgx.Connect(ctx, superURL)
	if err != nil {
		t.Fatalf("superuser connect: %v", err)
	}
	t.Cleanup(func() { _ = super.Close(context.Background()) })

	// Hold the account's row lock so the posting blocks inside submit_money_request.
	owner := ownerConn(t)
	if _, err := owner.Exec(ctx, "BEGIN"); err != nil {
		t.Fatalf("begin: %v", err)
	}
	if _, err := owner.Exec(ctx, "SELECT 1 FROM ledger.accounts WHERE id = $1 FOR UPDATE", a); err != nil {
		t.Fatalf("lock: %v", err)
	}

	key := "kill-wd-" + uuid.NewString()
	type result struct {
		res response
		err error
	}
	done := make(chan result, 1)
	go func() {
		res, err := e.send(http.MethodPost, moneyPath(a, "withdrawals"), &c, key,
			map[string]any{"amount_minor": 100, "currency": "NGN"})
		done <- result{res, err}
	}()

	var pid int32
	deadline := time.Now().Add(8 * time.Second)
	for {
		err := super.QueryRow(ctx, `
			SELECT pid FROM pg_stat_activity
			 WHERE usename = 'ledger_app' AND state = 'active' AND wait_event_type = 'Lock'
			   AND query ILIKE '%submit_money_request%'
			 LIMIT 1`).Scan(&pid)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			_, _ = owner.Exec(ctx, "ROLLBACK")
			t.Fatalf("no blocked posting backend found: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	var terminated bool
	if err := super.QueryRow(ctx, `SELECT pg_terminate_backend($1)`, pid).Scan(&terminated); err != nil || !terminated {
		_, _ = owner.Exec(ctx, "ROLLBACK")
		t.Fatalf("terminate backend: %v (terminated=%v)", err, terminated)
	}

	r := <-done
	if _, err := owner.Exec(ctx, "ROLLBACK"); err != nil {
		t.Fatalf("release owner lock: %v", err)
	}
	if r.err != nil {
		t.Fatalf("request: %v", r.err)
	}
	if r.res.Status != http.StatusServiceUnavailable || errCodeOf(t, r.res) != "UNAVAILABLE" {
		t.Fatalf("response = %d %s, want 503 UNAVAILABLE", r.res.Status, r.res.Body)
	}

	if n := e.count(`SELECT count(*) FROM ledger.idempotency_keys WHERE idempotency_key = $1`, key); n != 0 {
		t.Fatalf("idempotency rows after a terminated backend = %d, want 0", n)
	}
	if n := e.count(`SELECT count(*) FROM ledger.journal_transactions WHERE initiated_by_customer_id = $1 AND kind = 'WITHDRAWAL'`, c); n != 0 {
		t.Fatalf("withdrawals after a terminated backend = %d, want 0", n)
	}
	if n := e.count(`SELECT count(*) FROM ledger.audit_events WHERE actor_customer_id = $1 AND event_type = 'POSTED'`, c); n != 1 {
		t.Fatalf("audit events = %d, want 1 (the deposit)", n)
	}
	if got := e.balance(a); got != 1000 {
		t.Fatalf("balance = %d, want 1000", got)
	}

	// The pool replaces the dead connection. The same key now posts once and replays after that.
	retry := e.call(http.MethodPost, moneyPath(a, "withdrawals"), &c, key,
		map[string]any{"amount_minor": 100, "currency": "NGN"})
	if retry.Status != http.StatusCreated {
		t.Fatalf("retry = %d %s, want 201", retry.Status, retry.Body)
	}
	again := e.call(http.MethodPost, moneyPath(a, "withdrawals"), &c, key,
		map[string]any{"amount_minor": 100, "currency": "NGN"})
	if again.Status != http.StatusCreated || again.Header.Get("Idempotent-Replayed") != "true" {
		t.Fatalf("second retry = %d replayed=%q", again.Status, again.Header.Get("Idempotent-Replayed"))
	}
	if got := e.balance(a); got != 900 {
		t.Fatalf("balance after retry = %d, want 900", got)
	}
}

// TestLockTimeoutIsUnavailableNotInternal: a request that waits on a locked account longer than lock_timeout (3s) is
// answered 503 UNAVAILABLE, not 500 INTERNAL. The statement is aborted, so nothing is stored, and the same key then
// posts once. A full-suite run on a starved machine returned 500 for 97 of 100 queued withdrawals before this was
// mapped: 55P03 is ordinary contention, not a server fault.
func TestLockTimeoutIsUnavailableNotInternal(t *testing.T) {
	e := newEnv(t)
	c := e.newCustomer()
	a := e.newAccount(c)
	e.deposit(c, a, "lt-dep", 1000)

	owner := ownerConn(t)
	ctx := context.Background()
	if _, err := owner.Exec(ctx, "BEGIN"); err != nil {
		t.Fatalf("begin: %v", err)
	}
	t.Cleanup(func() { _, _ = owner.Exec(context.Background(), "ROLLBACK") })
	if _, err := owner.Exec(ctx, "SELECT 1 FROM ledger.accounts WHERE id = $1 FOR UPDATE", a); err != nil {
		t.Fatalf("lock: %v", err)
	}

	key := "lt-wd-" + uuid.NewString()
	start := time.Now()
	res := e.call(http.MethodPost, moneyPath(a, "withdrawals"), &c, key,
		map[string]any{"amount_minor": 100, "currency": "NGN"})
	waited := time.Since(start)
	if _, err := owner.Exec(ctx, "ROLLBACK"); err != nil {
		t.Fatalf("release lock: %v", err)
	}

	if res.Status != http.StatusServiceUnavailable || errCodeOf(t, res) != "UNAVAILABLE" {
		t.Fatalf("lock timeout = %d %s, want 503 UNAVAILABLE", res.Status, res.Body)
	}
	if waited < 2500*time.Millisecond {
		t.Fatalf("answered after %v: the request did not wait for lock_timeout, so this is not the case under test", waited)
	}
	if n := e.count(`SELECT count(*) FROM ledger.idempotency_keys WHERE idempotency_key = $1`, key); n != 0 {
		t.Fatalf("idempotency rows after a lock timeout = %d, want 0", n)
	}
	if got := e.balance(a); got != 1000 {
		t.Fatalf("balance = %d, want 1000", got)
	}

	retry := e.call(http.MethodPost, moneyPath(a, "withdrawals"), &c, key,
		map[string]any{"amount_minor": 100, "currency": "NGN"})
	if retry.Status != http.StatusCreated {
		t.Fatalf("retry = %d %s, want 201", retry.Status, retry.Body)
	}
	if got := e.balance(a); got != 900 {
		t.Fatalf("balance after retry = %d, want 900", got)
	}
}
