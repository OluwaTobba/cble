// Package httpapi holds HTTP routing, middleware, error responses, and graceful serving.
// Business rules live below this package. Handlers here only parse, call, and map.
package httpapi

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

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
	// Metrics receives request metrics and is served at /metrics. A nil value gets a private registry.
	Metrics *observability.Metrics
}

// entry is one registered route. The table is the single source for the mux and for Patterns, so the OpenAPI
// route-enumeration test cannot drift from what the server serves.
type entry struct {
	pattern string
	handler http.Handler
}

func entries(d Deps, rt routes, metrics http.Handler) []entry {
	h := func(f http.HandlerFunc) http.Handler { return f }
	return []entry{
		{"GET /healthz", h(healthz)},
		{"GET /readyz", h(readyz(d.Ping, d.Logger))},
		{"GET /metrics", metrics},
		{"POST /api/v1/customers", h(rt.createCustomer)},
		{"GET /api/v1/customers/{customer_id}", h(withIdentity(rt.getCustomer))},
		{"POST /api/v1/accounts", h(withIdentity(rt.createAccount))},
		{"GET /api/v1/accounts/{account_id}", h(withIdentity(rt.getAccount))},
		{"GET /api/v1/accounts/{account_id}/balance", h(withIdentity(rt.getBalance))},
		{"PATCH /api/v1/accounts/{account_id}/status", h(withIdentity(rt.changeStatus))},
		{"POST /api/v1/accounts/{account_id}/deposits", h(withIdentity(rt.deposit))},
		{"POST /api/v1/accounts/{account_id}/withdrawals", h(withIdentity(rt.withdraw))},
		{"POST /api/v1/transfers", h(withIdentity(rt.transfer))},
		{"POST /api/v1/transactions/{transaction_id}/reversals", h(withIdentity(rt.reverse))},
		{"GET /api/v1/accounts/{account_id}/statement", h(withIdentity(rt.statement))},
		{"GET /api/v1/accounts/{account_id}/transactions", h(withIdentity(rt.history))},
		{"GET /api/v1/transactions/{transaction_id}", h(withIdentity(rt.transactionDetail))},
	}
}

// Patterns lists every registered route pattern ("METHOD /path"), excluding the catch-all 404.
func Patterns() []string {
	var out []string
	for _, e := range entries(Deps{}, routes{}, http.NotFoundHandler()) {
		out = append(out, e.pattern)
	}
	return out
}

// NewHandler builds routes and middleware.
func NewHandler(d Deps) http.Handler {
	m := d.Metrics
	if m == nil {
		m = observability.NewMetrics()
	}
	mux := http.NewServeMux()
	metrics := promhttp.HandlerFor(m.Registry, promhttp.HandlerOpts{})
	for _, e := range entries(d, routes{svc: d.Service, logger: d.Logger}, metrics) {
		mux.Handle(e.pattern, e.handler)
	}
	mux.HandleFunc("/", notFound)

	patternOf := func(r *http.Request) string {
		_, pattern := mux.Handler(r)
		return pattern
	}
	return chain(mux,
		requestID,
		requestTimeout(d.Timeout),
		accessLog(d.Logger, m, patternOf),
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
