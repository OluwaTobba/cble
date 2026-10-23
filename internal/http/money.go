package httpapi

import (
	"net/http"

	"github.com/google/uuid"

	"core-banking-ledger-engine/internal/ledger"
	"core-banking-ledger-engine/internal/observability"
	"core-banking-ledger-engine/internal/service"
)

// Money-moving routes (architecture 13). Every one requires an Idempotency-Key header. The response for a
// replay is rebuilt from the same immutable rows as the original, so the body is identical (rule R1).

const idempotencyHeader = "Idempotency-Key"

// moneyBody is the shared shape for deposits and withdrawals.
type moneyBody struct {
	AmountMinor int64  `json:"amount_minor"`
	Currency    string `json:"currency"`
	Description string `json:"description"`
}

func requestIDOf(r *http.Request) string {
	return observability.RequestIDFrom(r.Context())
}

func (rt routes) deposit(w http.ResponseWriter, r *http.Request) {
	rt.moneyOnAccount(w, r, "deposit")
}

func (rt routes) withdraw(w http.ResponseWriter, r *http.Request) {
	rt.moneyOnAccount(w, r, "withdraw")
}

func (rt routes) moneyOnAccount(w http.ResponseWriter, r *http.Request, op string) {
	id, ok := pathUUID(w, r, "account_id")
	if !ok {
		return
	}
	var body moneyBody
	if err := decodeJSON(w, r, &body); err != nil {
		writeDecodeError(w, r, err)
		return
	}
	ctx := r.Context()
	actor := actorFrom(ctx)
	key := r.Header.Get(idempotencyHeader)

	var (
		out service.Outcome
		err error
	)
	if op == "deposit" {
		out, _, err = rt.svc.Deposit(ctx, actor, id, key, body.Currency, body.AmountMinor, body.Description, requestIDOf(r))
	} else {
		out, _, err = rt.svc.Withdraw(ctx, actor, id, key, body.Currency, body.AmountMinor, body.Description, requestIDOf(r))
	}
	if err != nil {
		writeServiceError(w, r, rt.logger, err)
		return
	}
	rt.respondOutcome(w, r, out, &id)
}

// transferBody is the request body for POST /transfers.
type transferBody struct {
	SourceAccountID      uuid.UUID `json:"source_account_id"`
	DestinationAccountID uuid.UUID `json:"destination_account_id"`
	AmountMinor          int64     `json:"amount_minor"`
	Currency             string    `json:"currency"`
	Description          string    `json:"description"`
}

func (rt routes) transfer(w http.ResponseWriter, r *http.Request) {
	var body transferBody
	if err := decodeJSON(w, r, &body); err != nil {
		writeDecodeError(w, r, err)
		return
	}
	out, _, err := rt.svc.Transfer(r.Context(), actorFrom(r.Context()), body.SourceAccountID,
		body.DestinationAccountID, r.Header.Get(idempotencyHeader), body.Currency, body.AmountMinor,
		body.Description, requestIDOf(r))
	if err != nil {
		writeServiceError(w, r, rt.logger, err)
		return
	}
	src := body.SourceAccountID
	rt.respondOutcome(w, r, out, &src)
}

func (rt routes) reverse(w http.ResponseWriter, r *http.Request) {
	id, ok := pathUUID(w, r, "transaction_id")
	if !ok {
		return
	}
	var body struct {
		Reason string `json:"reason"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeDecodeError(w, r, err)
		return
	}
	out, err := rt.svc.Reverse(r.Context(), actorFrom(r.Context()), id, r.Header.Get(idempotencyHeader),
		body.Reason, requestIDOf(r))
	if err != nil {
		writeServiceError(w, r, rt.logger, err)
		return
	}
	rt.respondOutcome(w, r, out, nil)
}

// respondOutcome writes the response for a money-moving request. COMPLETED returns 201 with the journal view.
// REJECTED returns the status for its stored error code. KEY_REUSED returns 422. Replays set Idempotent-Replayed.
func (rt routes) respondOutcome(w http.ResponseWriter, r *http.Request, out service.Outcome, account *uuid.UUID) {
	if out.Replayed {
		w.Header().Set("Idempotent-Replayed", "true")
	}
	switch out.Status {
	case "COMPLETED":
		j, err := rt.svc.JournalFor(r.Context(), out.JournalID, account)
		if err != nil {
			writeServiceError(w, r, rt.logger, err)
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{"transaction": j})
	case "REJECTED":
		api, known := ledger.ClassifyStored(out.ErrorCode)
		if !known {
			writeServiceError(w, r, rt.logger, errUnknownOutcome(out.ErrorCode))
			return
		}
		writeError(w, r, api.Status, api.Code, "The request was not accepted.")
	case "KEY_REUSED":
		writeError(w, r, http.StatusUnprocessableEntity, "IDEMPOTENCY_KEY_REUSED",
			"This Idempotency-Key was used with a different request.")
	default:
		writeServiceError(w, r, rt.logger, errUnknownOutcome(out.Status))
	}
}
