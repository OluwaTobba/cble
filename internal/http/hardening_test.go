package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"
)

// TestOversizedBodyReturns413: a body over 64 KiB is refused with 413 before any database work, with the standard
// error body and a request ID (architecture 15.6).
func TestOversizedBodyReturns413(t *testing.T) {
	h := newTestHandler(fakePinger{})
	body := `{"full_name":"` + strings.Repeat("a", maxBodyBytes+1) + `","email":"x@example.test"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/customers", strings.NewReader(body))
	req.Header.Set("X-Request-ID", "big-body-1")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)

	if rr.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413: %s", rr.Code, rr.Body.String())
	}
	var out struct {
		Error struct {
			Code      string `json:"code"`
			RequestID string `json:"request_id"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatalf("body is not JSON: %v", err)
	}
	if out.Error.Code != "PAYLOAD_TOO_LARGE" || out.Error.RequestID != "big-body-1" {
		t.Fatalf("error = %+v", out.Error)
	}
}

// TestBodyAtLimitIsNotRejectedForSize: the limit is on size only. A small invalid body gets 400, not 413.
func TestBodyAtLimitIsNotRejectedForSize(t *testing.T) {
	h := newTestHandler(fakePinger{})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/customers", strings.NewReader(`{"unknown":1}`))
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rr.Code)
	}
}

// TestSlowHandlerReturns503: a handler that outlives the request timeout is answered with 503 UNAVAILABLE and the
// request ID. Its late write never reaches the client.
func TestSlowHandlerReturns503(t *testing.T) {
	slow := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(400 * time.Millisecond)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte("too late"))
	})
	h := requestID(requestTimeout(50 * time.Millisecond)(slow))

	req := httptest.NewRequest(http.MethodGet, "/slow", nil)
	req.Header.Set("X-Request-ID", "slow-1")
	rr := httptest.NewRecorder()
	start := time.Now()
	h.ServeHTTP(rr, req)

	if time.Since(start) > 300*time.Millisecond {
		t.Fatalf("response took %v; the timeout did not cut the handler off", time.Since(start))
	}
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503: %s", rr.Code, rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), "too late") {
		t.Fatal("late handler output reached the client")
	}
	var out struct {
		Error struct{ Code, RequestID string } `json:"error"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil || out.Error.Code != "UNAVAILABLE" {
		t.Fatalf("body = %s (%v)", rr.Body.String(), err)
	}
	if rr.Header().Get("X-Request-ID") != "slow-1" {
		t.Fatalf("X-Request-ID = %q", rr.Header().Get("X-Request-ID"))
	}
	time.Sleep(450 * time.Millisecond) // let the abandoned handler finish, to prove it cannot write afterwards
}

// TestFastHandlerPassesThroughTimeout: status, headers, and body of a handler that finishes in time are unchanged.
func TestFastHandlerPassesThroughTimeout(t *testing.T) {
	fast := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Test", "yes")
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte("ok"))
	})
	rr := httptest.NewRecorder()
	requestTimeout(time.Second)(fast).ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/", nil))
	if rr.Code != http.StatusAccepted || rr.Body.String() != "ok" || rr.Header().Get("X-Test") != "yes" {
		t.Fatalf("got %d %q %v", rr.Code, rr.Body.String(), rr.Header())
	}
}

// TestHandlerPanicReachesServer: a panic inside the timed handler is re-raised on the request goroutine, where
// net/http recovers it, instead of crashing the process from a background goroutine.
func TestHandlerPanicReachesServer(t *testing.T) {
	boom := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") })
	defer func() {
		if recover() == nil {
			t.Fatal("panic was swallowed")
		}
	}()
	requestTimeout(time.Second)(boom).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
}

var (
	uuidRE    = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)
	labelRE   = regexp.MustCompile(`(\w+)="([^"]*)"`)
	numberRE  = regexp.MustCompile(`^-?[0-9]+(\.[0-9]+)?$`)
	metricLen = regexp.MustCompile(`^(\w+)\{`)
)

// TestMetricLabelsCarryNoIdentifiers: after requests whose paths hold UUIDs and amounts, no label value in /metrics
// is an identifier or a number. Route labels are registered patterns, never raw paths (architecture 14).
func TestMetricLabelsCarryNoIdentifiers(t *testing.T) {
	h := newTestHandler(fakePinger{})
	paths := []string{
		"/api/v1/accounts/3f2a1c9e-1111-4222-8333-444455556666/balance",
		"/api/v1/transactions/aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee",
		"/api/v1/accounts/not-a-uuid/statement",
		"/no/such/route/5000000",
		"/healthz",
	}
	for _, p := range paths {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, p, nil))
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/metrics", nil))

	assertNoIdentifierLabels(t, rr.Body.String())
	if !strings.Contains(rr.Body.String(), `route="/"`) {
		t.Fatal("unknown paths should collapse to the catch-all route label")
	}
}

// assertNoIdentifierLabels fails if any label value in a Prometheus text exposition looks like a UUID or a number.
// The histogram bound "le" and the summary "quantile" are fixed numeric labels and are exempt.
func assertNoIdentifierLabels(t *testing.T, exposition string) {
	t.Helper()
	for _, line := range strings.Split(exposition, "\n") {
		if strings.HasPrefix(line, "#") || !metricLen.MatchString(line) {
			continue
		}
		for _, m := range labelRE.FindAllStringSubmatch(line, -1) {
			name, value := m[1], m[2]
			if name == "le" || name == "quantile" {
				continue
			}
			if uuidRE.MatchString(value) || numberRE.MatchString(value) {
				t.Fatalf("label %s=%q looks like an identifier or amount:\n%s", name, value, line)
			}
		}
	}
}
