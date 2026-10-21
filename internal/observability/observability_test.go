package observability

import (
	"bytes"
	"context"
	"regexp"
	"strings"
	"testing"
)

func TestResolveRequestID(t *testing.T) {
	cases := []struct {
		name     string
		incoming string
		keep     bool
	}{
		{"valid kept", "req-123.abc_X", true},
		{"max length kept", strings.Repeat("a", 64), true},
		{"too long replaced", strings.Repeat("a", 65), false},
		{"empty replaced", "", false},
		{"header injection replaced", "x\r\nSet-Cookie: a", false},
		{"space replaced", "a b", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ResolveRequestID(tc.incoming)
			if tc.keep && got != tc.incoming {
				t.Fatalf("got %q, want incoming kept", got)
			}
			if !tc.keep && got == tc.incoming {
				t.Fatalf("got incoming %q, want generated", got)
			}
			if !regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`).MatchString(got) {
				t.Fatalf("resolved ID %q is not valid", got)
			}
		})
	}
}

func TestNewRequestIDUnique(t *testing.T) {
	a, b := NewRequestID(), NewRequestID()
	if a == b || len(a) != 32 {
		t.Fatalf("request IDs not unique or wrong length: %q %q", a, b)
	}
}

func TestRequestIDContext(t *testing.T) {
	ctx := WithRequestID(context.Background(), "abc")
	if got := RequestIDFrom(ctx); got != "abc" {
		t.Fatalf("RequestIDFrom = %q, want abc", got)
	}
	if got := RequestIDFrom(context.Background()); got != "" {
		t.Fatalf("empty context returned %q", got)
	}
}

func TestProductionLoggerIsJSON(t *testing.T) {
	var buf bytes.Buffer
	NewLogger(&buf, "production", "info").Info("hello", "k", "v")
	if !strings.HasPrefix(buf.String(), "{") {
		t.Fatalf("production log not JSON: %s", buf.String())
	}
}
