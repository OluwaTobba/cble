package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"

	"github.com/google/uuid"

	"core-banking-ledger-engine/internal/observability"
	"core-banking-ledger-engine/internal/service"
)

// Development identity (architecture 8.1). The X-Customer-ID header is NOT authentication. It exists so
// authorization boundaries can be exercised. Production configuration refuses this mode.
const customerHeader = "X-Customer-ID"

// maxBodyBytes is the request body limit (architecture 15.6).
const maxBodyBytes = 64 << 10

type identityKey struct{}

// withIdentity requires a valid X-Customer-ID and stores it in the request context.
func withIdentity(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		raw := r.Header.Get(customerHeader)
		id, err := uuid.Parse(raw)
		if raw == "" || err != nil {
			writeError(w, r, http.StatusUnauthorized, "UNAUTHENTICATED", "A valid X-Customer-ID header is required.")
			return
		}
		h(w, r.WithContext(context.WithValue(r.Context(), identityKey{}, id)))
	}
}

// actorFrom returns the caller set by withIdentity.
func actorFrom(ctx context.Context) uuid.UUID {
	id, _ := ctx.Value(identityKey{}).(uuid.UUID)
	return id
}

// decodeJSON reads a bounded JSON body into v. Unknown fields and trailing data are refused.
// Money fields are integers, so a decimal such as 5000.00 fails to decode (architecture 9).
func decodeJSON(w http.ResponseWriter, r *http.Request, v any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return errBodyTooLarge
		}
		return errBadBody
	}
	if _, err := dec.Token(); err != io.EOF {
		return errBadBody
	}
	return nil
}

var (
	errBadBody      = errors.New("invalid request body")
	errBodyTooLarge = errors.New("request body too large")
)

// writeDecodeError maps a body decoding failure to its response.
func writeDecodeError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, errBodyTooLarge) {
		writeError(w, r, http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE", "The request body is too large.")
		return
	}
	writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "The request body is not valid JSON for this operation.")
}

// errUnknownOutcome reports a database outcome this code does not recognize. It is an internal error.
func errUnknownOutcome(s string) error {
	return fmt.Errorf("unrecognized outcome %q", s)
}

// writeServiceError maps a service error to the closed API error enum. Internal causes are logged, never shown.
func writeServiceError(w http.ResponseWriter, r *http.Request, logger *slog.Logger, err error) {
	var se *service.Error
	if errors.As(err, &se) {
		if se.Cause != nil {
			logger.ErrorContext(r.Context(), "internal error", "error", se.Cause.Error(),
				"request_id", observability.RequestIDFrom(r.Context()))
		}
		writeError(w, r, se.Status, se.Code, se.Message)
		return
	}
	logger.ErrorContext(r.Context(), "unexpected error", "error", err.Error(),
		"request_id", observability.RequestIDFrom(r.Context()))
	writeError(w, r, http.StatusInternalServerError, "INTERNAL", "An unexpected error occurred.")
}
