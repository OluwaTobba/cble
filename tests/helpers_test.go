// Package tests holds black-box tests. They run the real HTTP handler and the service against a PostgreSQL
// database that has been migrated from empty, connected as ledger_app, the role the API uses.
//
//	TEST_APP_DATABASE_URL       ledger_app
//	TEST_MIGRATOR_DATABASE_URL  ledger_migrator (for owner-level lock holding in the transient-failure test)
//
// Tests skip when their variables are absent. scripts/test-db.ps1 sets them for the Compose network.
package tests

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	httpapi "core-banking-ledger-engine/internal/http"
	"core-banking-ledger-engine/internal/observability"
	"core-banking-ledger-engine/internal/service"
	"core-banking-ledger-engine/internal/store"
)

// env is one test's view of the system: a pool as ledger_app, the service, and an HTTP server.
type env struct {
	t    *testing.T
	pool *pgxpool.Pool
	svc  *service.Service
	srv  *httptest.Server
	m    *observability.Metrics
	// logs holds the server-side error log, so a test can show the cause behind a 500.
	logs *syncBuffer
}

// syncBuffer is a bytes.Buffer safe for the logger and the test to use from different goroutines.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func newEnv(t *testing.T) *env {
	t.Helper()
	appURL := os.Getenv("TEST_APP_DATABASE_URL")
	if appURL == "" {
		t.Skip("TEST_APP_DATABASE_URL not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	pool, err := store.NewPool(ctx, appURL, 16, store.SessionOptions{})
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	t.Cleanup(pool.Close)
	m := observability.NewMetrics()
	m.RegisterPool(pool)
	svc := service.New(pool, service.WithRecorder(m))
	logs := &syncBuffer{}
	h := httpapi.NewHandler(httpapi.Deps{
		Logger:  slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelError})),
		Ping:    pool,
		Timeout: 10 * time.Second,
		Service: svc,
		Metrics: m,
	})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return &env{t: t, pool: pool, svc: svc, srv: srv, m: m, logs: logs}
}

// ownerConn opens a dedicated session as ledger_owner. It is used only to hold locks in failure tests.
func ownerConn(t *testing.T) *pgx.Conn {
	t.Helper()
	url := os.Getenv("TEST_MIGRATOR_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_MIGRATOR_DATABASE_URL not set")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatalf("owner connect: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	if _, err := conn.Exec(ctx, "SET ROLE ledger_owner"); err != nil {
		t.Fatalf("set role: %v", err)
	}
	return conn
}

// response is one HTTP exchange.
type response struct {
	Status int
	Header http.Header
	Body   []byte
}

func (r response) JSON(t *testing.T) map[string]any {
	t.Helper()
	var m map[string]any
	if len(r.Body) == 0 {
		return m
	}
	if err := json.Unmarshal(r.Body, &m); err != nil {
		t.Fatalf("response is not JSON (%d): %s", r.Status, r.Body)
	}
	return m
}

// call sends one request. A nil customer omits X-Customer-ID. An empty key omits Idempotency-Key.
// body may be nil, a string (sent raw), or any value (marshalled as JSON).
func (e *env) call(method, path string, customer *uuid.UUID, key string, body any) response {
	e.t.Helper()
	var reader io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		reader = bytes.NewBufferString(b)
	default:
		raw, err := json.Marshal(b)
		if err != nil {
			e.t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, e.srv.URL+path, reader)
	if err != nil {
		e.t.Fatalf("request: %v", err)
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
		e.t.Fatalf("do %s %s: %v", method, path, err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	return response{Status: res.StatusCode, Header: res.Header, Body: raw}
}

var emailSeq = 0

// newCustomer creates a customer through the API and returns its ID.
func (e *env) newCustomer() uuid.UUID {
	e.t.Helper()
	emailSeq++
	email := fmt.Sprintf("tc-%s-%d@example.test", uuid.NewString(), emailSeq)
	res := e.call(http.MethodPost, "/api/v1/customers", nil, "",
		map[string]any{"full_name": "Test Customer", "email": email})
	if res.Status != http.StatusCreated {
		e.t.Fatalf("create customer: %d %s", res.Status, res.Body)
	}
	return uuid.MustParse(res.JSON(e.t)["id"].(string))
}

// newAccount creates an NGN account for the customer and returns its ID.
func (e *env) newAccount(c uuid.UUID) uuid.UUID {
	e.t.Helper()
	res := e.call(http.MethodPost, "/api/v1/accounts", &c, "", map[string]any{"currency": "NGN"})
	if res.Status != http.StatusCreated {
		e.t.Fatalf("create account: %d %s", res.Status, res.Body)
	}
	return uuid.MustParse(res.JSON(e.t)["account_id"].(string))
}

// deposit credits an account through the API and requires success.
func (e *env) deposit(c, account uuid.UUID, key string, amount int64) map[string]any {
	e.t.Helper()
	res := e.call(http.MethodPost, "/api/v1/accounts/"+account.String()+"/deposits", &c, key,
		map[string]any{"amount_minor": amount, "currency": "NGN"})
	if res.Status != http.StatusCreated {
		e.t.Fatalf("deposit %s: %d %s", key, res.Status, res.Body)
	}
	return res.JSON(e.t)
}

// balance reads the projection through the database.
func (e *env) balance(account uuid.UUID) int64 {
	e.t.Helper()
	var b int64
	if err := e.pool.QueryRow(context.Background(),
		`SELECT balance_minor FROM ledger.accounts WHERE id = $1`, account).Scan(&b); err != nil {
		e.t.Fatalf("balance: %v", err)
	}
	return b
}

// count runs a count query.
func (e *env) count(sql string, args ...any) int64 {
	e.t.Helper()
	var n int64
	if err := e.pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		e.t.Fatalf("count: %v", err)
	}
	return n
}

// pgErrCode returns the SQLSTATE of a server error, or "".
func pgErrCode(err error) string {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.Code
	}
	return ""
}

// replayEqual compares two response bodies after removing error.request_id, which is per request (rule R1).
func replayEqual(t *testing.T, a, b []byte) bool {
	t.Helper()
	strip := func(raw []byte) any {
		var v map[string]any
		if err := json.Unmarshal(raw, &v); err != nil {
			t.Fatalf("not JSON: %s", raw)
		}
		if e, ok := v["error"].(map[string]any); ok {
			delete(e, "request_id")
		}
		return v
	}
	ja, _ := json.Marshal(strip(a))
	jb, _ := json.Marshal(strip(b))
	return bytes.Equal(ja, jb)
}
