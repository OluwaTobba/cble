// Package observability provides the structured logger, request-ID handling, and metric registry.
package observability

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"log/slog"
	"regexp"
)

type ctxKey struct{}

// validRequestID accepts 1 to 64 characters of letters, digits, dot, underscore, or hyphen.
var validRequestID = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// NewLogger returns a slog logger. Production uses JSON. Other environments use text.
func NewLogger(w io.Writer, env, level string) *slog.Logger {
	var lv slog.Level
	switch level {
	case "debug":
		lv = slog.LevelDebug
	case "warn":
		lv = slog.LevelWarn
	case "error":
		lv = slog.LevelError
	default:
		lv = slog.LevelInfo
	}
	opts := &slog.HandlerOptions{Level: lv}
	if env == "production" {
		return slog.New(slog.NewJSONHandler(w, opts))
	}
	return slog.New(slog.NewTextHandler(w, opts))
}

// ResolveRequestID returns the incoming ID if it is valid, otherwise a newly generated one.
func ResolveRequestID(incoming string) string {
	if validRequestID.MatchString(incoming) {
		return incoming
	}
	return NewRequestID()
}

// NewRequestID returns 16 random bytes encoded as hex.
func NewRequestID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand failing is not recoverable for a service. Surface it rather than emit a weak ID.
		panic("observability: crypto/rand failed: " + err.Error())
	}
	return hex.EncodeToString(b[:])
}

// WithRequestID stores the request ID in the context.
func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, ctxKey{}, id)
}

// RequestIDFrom returns the request ID stored in the context, or the empty string.
func RequestIDFrom(ctx context.Context) string {
	id, _ := ctx.Value(ctxKey{}).(string)
	return id
}
