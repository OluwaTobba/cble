package httpapi

import (
	"net/http"

	"core-banking-ledger-engine/internal/service"
)

// Read routes for statements, history, and transaction detail (architecture 12, 13). Each handler parses the path
// and query, then calls the service, which runs the ownership and cursor checks in order (architecture 12.6).

func (rt routes) statement(w http.ResponseWriter, r *http.Request) {
	id, ok := pathUUID(w, r, "account_id")
	if !ok {
		return
	}
	out, err := rt.svc.Statement(r.Context(), actorFrom(r.Context()), id, pageParams(r))
	if err != nil {
		writeServiceError(w, r, rt.logger, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (rt routes) history(w http.ResponseWriter, r *http.Request) {
	id, ok := pathUUID(w, r, "account_id")
	if !ok {
		return
	}
	out, err := rt.svc.History(r.Context(), actorFrom(r.Context()), id, pageParams(r))
	if err != nil {
		writeServiceError(w, r, rt.logger, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (rt routes) transactionDetail(w http.ResponseWriter, r *http.Request) {
	id, ok := pathUUID(w, r, "transaction_id")
	if !ok {
		return
	}
	out, err := rt.svc.TransactionDetail(r.Context(), actorFrom(r.Context()), id)
	if err != nil {
		writeServiceError(w, r, rt.logger, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// pageParams reads the paging query parameters. Validation happens in the service, in the order of architecture 12.6.
func pageParams(r *http.Request) service.PageParams {
	q := r.URL.Query()
	return service.PageParams{
		From:   q.Get("from"),
		To:     q.Get("to"),
		Limit:  q.Get("limit"),
		Cursor: q.Get("cursor"),
	}
}
