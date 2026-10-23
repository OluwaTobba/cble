package httpapi

import (
	"log/slog"
	"net/http"

	"github.com/google/uuid"

	"core-banking-ledger-engine/internal/service"
)

// routes holds the collaborators the handlers share.
type routes struct {
	svc    *service.Service
	logger *slog.Logger
}

// pathUUID reads a UUID path value. An invalid value is reported as not found, so the response does not
// reveal anything about the ID space.
func pathUUID(w http.ResponseWriter, r *http.Request, name string) (uuid.UUID, bool) {
	id, err := uuid.Parse(r.PathValue(name))
	if err != nil {
		writeError(w, r, http.StatusNotFound, "NOT_FOUND", "The requested resource was not found.")
		return uuid.Nil, false
	}
	return id, true
}

func (rt routes) createCustomer(w http.ResponseWriter, r *http.Request) {
	var body struct {
		FullName string `json:"full_name"`
		Email    string `json:"email"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeDecodeError(w, r, err)
		return
	}
	c, err := rt.svc.CreateCustomer(r.Context(), body.FullName, body.Email)
	if err != nil {
		writeServiceError(w, r, rt.logger, err)
		return
	}
	writeJSON(w, http.StatusCreated, c)
}

func (rt routes) getCustomer(w http.ResponseWriter, r *http.Request) {
	id, ok := pathUUID(w, r, "customer_id")
	if !ok {
		return
	}
	c, err := rt.svc.GetCustomer(r.Context(), actorFrom(r.Context()), id)
	if err != nil {
		writeServiceError(w, r, rt.logger, err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

func (rt routes) createAccount(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Currency string `json:"currency"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeDecodeError(w, r, err)
		return
	}
	a, err := rt.svc.CreateAccount(r.Context(), actorFrom(r.Context()), body.Currency)
	if err != nil {
		writeServiceError(w, r, rt.logger, err)
		return
	}
	writeJSON(w, http.StatusCreated, a)
}

func (rt routes) getAccount(w http.ResponseWriter, r *http.Request) {
	id, ok := pathUUID(w, r, "account_id")
	if !ok {
		return
	}
	a, err := rt.svc.GetAccount(r.Context(), actorFrom(r.Context()), id)
	if err != nil {
		writeServiceError(w, r, rt.logger, err)
		return
	}
	writeJSON(w, http.StatusOK, a)
}

func (rt routes) getBalance(w http.ResponseWriter, r *http.Request) {
	id, ok := pathUUID(w, r, "account_id")
	if !ok {
		return
	}
	a, err := rt.svc.GetAccount(r.Context(), actorFrom(r.Context()), id)
	if err != nil {
		writeServiceError(w, r, rt.logger, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"account_id":    a.ID,
		"currency":      a.Currency,
		"balance_minor": a.BalanceMinor,
	})
}

func (rt routes) changeStatus(w http.ResponseWriter, r *http.Request) {
	id, ok := pathUUID(w, r, "account_id")
	if !ok {
		return
	}
	var body struct {
		Status string `json:"status"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeDecodeError(w, r, err)
		return
	}
	switch body.Status {
	case "ACTIVE", "FROZEN", "CLOSED":
	default:
		writeError(w, r, http.StatusBadRequest, "INVALID_REQUEST", "status must be ACTIVE, FROZEN, or CLOSED.")
		return
	}
	status, err := rt.svc.ChangeStatus(r.Context(), actorFrom(r.Context()), id, body.Status, requestIDOf(r))
	if err != nil {
		writeServiceError(w, r, rt.logger, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"account_id": id, "status": status})
}
