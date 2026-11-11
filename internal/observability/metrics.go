package observability

import (
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
)

// Metrics owns the registry and every metric the service exports (architecture 14). Labels are bounded enums only:
// route patterns, status classes, posting kinds, outcome names, and SQLSTATE codes from fixed lists. No label ever
// carries an account ID, transaction ID, customer ID, key, or amount. Values outside a list collapse to "other".
type Metrics struct {
	Registry *prometheus.Registry

	requests   *prometheus.CounterVec
	duration   *prometheus.HistogramVec
	posting    *prometheus.CounterVec
	idem       *prometheus.CounterVec
	retries    *prometheus.CounterVec
	invariants *prometheus.CounterVec
}

// Bounded label values.
var (
	postingKinds     = []string{"DEPOSIT", "WITHDRAWAL", "TRANSFER", "REVERSAL"}
	postingOutcomes  = []string{"COMPLETED", "REJECTED"}
	rejectionCodes   = []string{"LG010", "LG011", "LG012", "LG013", "LG014", "LG015", "LG016", "LG017", "LG030"}
	idempotencyKinds = []string{"new", "replayed", "key_reused"}
	retrySQLStates   = []string{"40P01", "40001"}
	// invariantCodes are the failures that should never happen on a posting path (architecture 14).
	invariantCodes = []string{"LG001", "LG002", "LG003", "LG020", "22003", "23514"}
)

// NewMetrics builds a registry with all service metrics. Each Metrics has its own registry, so tests can run in
// parallel and a process can build more than one.
func NewMetrics() *Metrics {
	m := &Metrics{
		Registry: prometheus.NewRegistry(),
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "ledger_http_requests_total", Help: "HTTP requests by route pattern and status class."},
			[]string{"route", "status_class"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "ledger_http_request_duration_seconds", Help: "HTTP request latency by route pattern and status class.",
			Buckets: prometheus.DefBuckets},
			[]string{"route", "status_class"}),
		posting: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "ledger_posting_outcomes_total",
			Help: "First-time money requests by kind, outcome, and stored rejection code. Reversals are kind REVERSAL."},
			[]string{"kind", "outcome", "code"}),
		idem: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "ledger_idempotency_outcomes_total", Help: "Money requests by idempotency outcome."},
			[]string{"outcome"}),
		retries: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "ledger_retries_total", Help: "Retried database calls by SQLSTATE."},
			[]string{"sqlstate"}),
		invariants: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "ledger_invariant_violations_total",
			Help: "Database invariant failures on posting paths. This should stay zero."},
			[]string{"code"}),
	}
	m.Registry.MustRegister(m.requests, m.duration, m.posting, m.idem, m.retries, m.invariants,
		collectors.NewGoCollector())
	return m
}

// RegisterPool exports pool statistics as gauges and counters.
func (m *Metrics) RegisterPool(p *pgxpool.Pool) {
	gauge := func(name, help string, f func(*pgxpool.Stat) float64) {
		m.Registry.MustRegister(prometheus.NewGaugeFunc(
			prometheus.GaugeOpts{Name: name, Help: help}, func() float64 { return f(p.Stat()) }))
	}
	counter := func(name, help string, f func(*pgxpool.Stat) float64) {
		m.Registry.MustRegister(prometheus.NewCounterFunc(
			prometheus.CounterOpts{Name: name, Help: help}, func() float64 { return f(p.Stat()) }))
	}
	gauge("ledger_db_pool_acquired_connections", "Connections in use.",
		func(s *pgxpool.Stat) float64 { return float64(s.AcquiredConns()) })
	gauge("ledger_db_pool_idle_connections", "Idle connections.",
		func(s *pgxpool.Stat) float64 { return float64(s.IdleConns()) })
	gauge("ledger_db_pool_total_connections", "Open connections.",
		func(s *pgxpool.Stat) float64 { return float64(s.TotalConns()) })
	gauge("ledger_db_pool_max_connections", "Configured pool maximum.",
		func(s *pgxpool.Stat) float64 { return float64(s.MaxConns()) })
	counter("ledger_db_pool_acquires_total", "Successful connection acquisitions.",
		func(s *pgxpool.Stat) float64 { return float64(s.AcquireCount()) })
	counter("ledger_db_pool_acquires_canceled_total", "Acquisitions canceled while waiting.",
		func(s *pgxpool.Stat) float64 { return float64(s.CanceledAcquireCount()) })
}

// ObserveRequest records one HTTP request. route must be a registered pattern or "unmatched".
func (m *Metrics) ObserveRequest(route, statusClass string, seconds float64) {
	m.requests.WithLabelValues(route, statusClass).Inc()
	m.duration.WithLabelValues(route, statusClass).Observe(seconds)
}

// Posting records the first execution of a money request. Replays and key reuse are counted by Idempotency only.
func (m *Metrics) Posting(kind, outcome, code string) {
	if code != "" {
		code = bounded(code, rejectionCodes)
	} else {
		code = "none"
	}
	m.posting.WithLabelValues(bounded(kind, postingKinds), bounded(outcome, postingOutcomes), code).Inc()
}

// Idempotency records how a money request met the idempotency table: new, replayed, or key_reused.
func (m *Metrics) Idempotency(outcome string) {
	m.idem.WithLabelValues(bounded(outcome, idempotencyKinds)).Inc()
}

// Retry records one retried database call.
func (m *Metrics) Retry(sqlstate string) {
	m.retries.WithLabelValues(bounded(sqlstate, retrySQLStates)).Inc()
}

// Invariant records a failure that should never occur. An alert on this counter is the intended use.
func (m *Metrics) Invariant(code string) {
	m.invariants.WithLabelValues(bounded(code, invariantCodes)).Inc()
}

// IsInvariantCode reports whether a SQLSTATE is one of the invariant failures counted by Invariant.
func IsInvariantCode(code string) bool {
	for _, c := range invariantCodes {
		if c == code {
			return true
		}
	}
	return false
}

// bounded returns v if it is in allowed, otherwise "other". This keeps label cardinality fixed.
func bounded(v string, allowed []string) string {
	for _, a := range allowed {
		if a == v {
			return v
		}
	}
	return "other"
}
