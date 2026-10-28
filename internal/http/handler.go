// Package httpapi holds HTTP routing, middleware, error responses, and graceful serving.
// Business rules live below this package. Handlers here only parse, call, and map.
package httpapi

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"core-banking-ledger-engine/internal/observability"
	"core-banking-ledger-engine/internal/service"
)

// Pinger is satisfied by *pgxpool.Pool. An interface keeps readiness testable without a database.
type Pinger interface {
	Ping(ctx context.Context) error
}

// Deps are the collaborators the handler needs.
type Deps struct {
	Logger  *slog.Logger
	Ping    Pinger
	Timeout time.Duration
	Service *service.Service
}

// NewHandler builds routes and middleware. Metrics use a private registry, so tests can run in parallel.
func NewHandler(d Deps) http.Handler {
	reg := prometheus.NewRegistry()
	requests := prometheus.NewCounterVec(
		prometheus.CounterOpts{Name: "ledger_http_requests_total", Help: "HTTP requests by route pattern and status class."},
		[]string{"route", "status_class"},
	)
	reg.MustRegister(requests)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", healthz)
	mux.HandleFunc("GET /readyz", readyz(d.Ping, d.Logger))
	mux.Handle("GET /metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{}))
	rt := routes{svc: d.Service, logger: d.Logger}
	mux.HandleFunc("POST /api/v1/customers", rt.createCustomer)
	mux.HandleFunc("GET /api/v1/customers/{customer_id}", withIdentity(rt.getCustomer))
	mux.HandleFunc("POST /api/v1/accounts", withIdentity(rt.createAccount))
	mux.HandleFunc("GET /api/v1/accounts/{account_id}", withIdentity(rt.getAccount))
	mux.HandleFunc("GET /api/v1/accounts/{account_id}/balance", withIdentity(rt.getBalance))
	mux.HandleFunc("PATCH /api/v1/accounts/{account_id}/status", withIdentity(rt.changeStatus))
	mux.HandleFunc("POST /api/v1/accounts/{account_id}/deposits", withIdentity(rt.deposit))
	mux.HandleFunc("POST /api/v1/accounts/{account_id}/withdrawals", withIdentity(rt.withdraw))
	mux.HandleFunc("POST /api/v1/transfers", withIdentity(rt.transfer))
	mux.HandleFunc("POST /api/v1/transactions/{transaction_id}/reversals", withIdentity(rt.reverse))
	mux.HandleFunc("GET /api/v1/accounts/{account_id}/statement", withIdentity(rt.statement))
	mux.HandleFunc("GET /api/v1/accounts/{account_id}/transactions", withIdentity(rt.history))
	mux.HandleFunc("GET /api/v1/transactions/{transaction_id}", withIdentity(rt.transactionDetail))
	mux.HandleFunc("/", notFound)

	patternOf := func(r *http.Request) string {
		_, pattern := mux.Handler(r)
		return pattern
	}
	return chain(mux,
		requestID,
		requestTimeout(d.Timeout),
		accessLog(d.Logger, requests, patternOf),
	)
}

func healthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func readyz(p Pinger, logger *slog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := p.Ping(ctx); err != nil {
			// The cause is logged for operators and never returned to the client.
			logger.WarnContext(r.Context(), "readiness check failed", "error", err.Error())
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unavailable"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
	}
}

func notFound(w http.ResponseWriter, r *http.Request) {
	writeError(w, r, http.StatusNotFound, "NOT_FOUND", "The requested resource was not found.")
}

// writeError emits the structured error body from architecture §13.
func writeError(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]string{
			"code":       code,
			"message":    message,
			"request_id": observability.RequestIDFrom(r.Context()),
		},
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func chain(h http.Handler, mw ...func(http.Handler) http.Handler) http.Handler {
	for i := len(mw) - 1; i >= 0; i-- {
		h = mw[i](h)
	}
	return h
}
