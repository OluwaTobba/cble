package ledger

// APIError is what a client sees for a database rejection (architecture 5.6, 13).
type APIError struct {
	Status int    // HTTP status
	Code   string // closed API error code
}

// apiByLG maps each business rejection that is stored under an idempotency key (architecture 7.4).
// The keys must equal the SQLSTATE list in submit_money_request. TestStoredRejectionsMatchFunction checks this.
var apiByLG = map[string]APIError{
	"LG010": {422, "ACCOUNT_NOT_ACTIVE"},
	"LG011": {422, "CURRENCY_MISMATCH"},
	"LG012": {422, "INSUFFICIENT_FUNDS"},
	"LG013": {409, "ALREADY_REVERSED"},
	"LG014": {422, "INVALID_POSTING"},
	"LG015": {404, "NOT_FOUND"},
	"LG016": {409, "NOT_REVERSIBLE"},
	"LG017": {404, "NOT_FOUND"},
	"LG030": {422, "BALANCE_LIMIT_EXCEEDED"},
}

// validation errors raised before the key lookup. They are never stored, so a corrected request may reuse the key.
var apiByValidation = map[string]APIError{
	"LG031": {422, "INVALID_POSTING"},
	"LG032": {422, "INVALID_AMOUNT"},
	"LG033": {400, "INVALID_IDEMPOTENCY_KEY"},
	"LG018": {409, "INVALID_TRANSITION"},
	"LG019": {409, "ACCOUNT_NOT_EMPTY"},
}

// StoredRejections returns the SQLSTATE codes that submit_money_request stores as REJECTED.
func StoredRejections() []string {
	out := make([]string, 0, len(apiByLG))
	for code := range apiByLG {
		out = append(out, code)
	}
	return out
}

// ClassifyStored maps a stored rejection's SQLSTATE to its API error. ok is false for codes not stored.
func ClassifyStored(sqlstate string) (APIError, bool) {
	e, ok := apiByLG[sqlstate]
	return e, ok
}

// ClassifyValidation maps a pre-lookup validation SQLSTATE to its API error.
func ClassifyValidation(sqlstate string) (APIError, bool) {
	e, ok := apiByValidation[sqlstate]
	return e, ok
}

// APICodes returns every API error code a database rejection can produce, without duplicates, in no fixed order.
// The OpenAPI test uses it to check that the specification documents each one.
func APICodes() []string {
	seen := map[string]bool{}
	var out []string
	for _, m := range []map[string]APIError{apiByLG, apiByValidation} {
		for _, e := range m {
			if !seen[e.Code] {
				seen[e.Code] = true
				out = append(out, e.Code)
			}
		}
	}
	return out
}
