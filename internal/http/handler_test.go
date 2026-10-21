package httpapi

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type fakePinger struct{ err error }

func (f fakePinger) Ping(context.Context) error { return f.err }

func newTestHandler(p Pinger) http.Handler {
	return NewHandler(Deps{
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		Ping:    p,
		Timeout: 5 * time.Second,
	})
}

func TestHealthzOK(t *testing.T) {
	rr := httptest.NewRecorder()
	newTestHandler(fakePinger{}).ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rr.Code)
	}
}

func TestReadyzStatuses(t *testing.T) {
	ok := httptest.NewRecorder()
	newTestHandler(fakePinger{}).ServeHTTP(ok, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if ok.Code != http.StatusOK {
		t.Fatalf("ready status = %d, want 200", ok.Code)
	}

	down := httptest.NewRecorder()
	newTestHandler(fakePinger{err: errors.New("dial tcp 10.0.0.5:5432: password=HUNTER2")}).
		ServeHTTP(down, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if down.Code != http.StatusServiceUnavailable {
		t.Fatalf("unready status = %d, want 503", down.Code)
	}
	if strings.Contains(down.Body.String(), "HUNTER2") || strings.Contains(down.Body.String(), "10.0.0.5") {
		t.Fatalf("readiness body leaks the database error: %s", down.Body.String())
	}
}

func TestRequestIDEchoedAndGenerated(t *testing.T) {
	h := newTestHandler(fakePinger{})

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	req.Header.Set("X-Request-ID", "client-42")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if got := rr.Header().Get("X-Request-ID"); got != "client-42" {
		t.Fatalf("echoed ID = %q, want client-42", got)
	}

	bad := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	bad.Header.Set("X-Request-ID", strings.Repeat("z", 200))
	rr2 := httptest.NewRecorder()
	h.ServeHTTP(rr2, bad)
	if got := rr2.Header().Get("X-Request-ID"); got == "" || len(got) > 64 {
		t.Fatalf("generated ID = %q, want a new valid ID", got)
	}
}

func TestUnknownPathJSON404WithRequestID(t *testing.T) {
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/nope", nil)
	req.Header.Set("X-Request-ID", "trace-1")
	newTestHandler(fakePinger{}).ServeHTTP(rr, req)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rr.Code)
	}
	body := rr.Body.String()
	if !strings.Contains(body, `"code":"NOT_FOUND"`) || !strings.Contains(body, `"request_id":"trace-1"`) {
		t.Fatalf("unexpected 404 body: %s", body)
	}
}

func TestMetricsLabelsUseRoutePatternNotPath(t *testing.T) {
	h := newTestHandler(fakePinger{})
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/healthz", nil))
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body := rr.Body.String()
	if !strings.Contains(body, `route="GET /healthz"`) {
		t.Fatalf("metrics missing route pattern label:\n%s", body)
	}
}

// TestServeDrainsInFlightRequest starts a slow request, cancels the server context while it runs,
// and checks that the request still completes and Serve returns nil within the shutdown window.
func TestServeDrainsInFlightRequest(t *testing.T) {
	slow := http.NewServeMux()
	started := make(chan struct{})
	slow.HandleFunc("GET /slow", func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		time.Sleep(400 * time.Millisecond)
		_, _ = w.Write([]byte("done"))
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	serveErr := make(chan error, 1)
	go func() { serveErr <- Serve(ctx, ln, slow, 5*time.Second) }()

	respCh := make(chan string, 1)
	go func() {
		resp, err := http.Get("http://" + ln.Addr().String() + "/slow")
		if err != nil {
			respCh <- "error: " + err.Error()
			return
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		respCh <- string(b)
	}()

	<-started
	cancel()

	select {
	case body := <-respCh:
		if body != "done" {
			t.Fatalf("in-flight response = %q, want done", body)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("in-flight request did not complete")
	}
	select {
	case err := <-serveErr:
		if err != nil {
			t.Fatalf("Serve returned %v, want nil", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Serve did not return after shutdown")
	}
}
