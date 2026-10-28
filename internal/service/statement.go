package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"core-banking-ledger-engine/internal/store/db"
)

// Statements and history (architecture 12). A statement is a series of HTTP requests with no database transaction
// across them. The first request fixes the window (f, t) in one query. Later requests carry the window in an
// opaque cursor and never recompute it.

const (
	defaultPageSize = 50
	maxPageSize     = 200
	// maxCursorBytes bounds the cursor string before it is decoded (architecture 12.6, step 5).
	maxCursorBytes = 512
	// cursorVersion is the only cursor version issued or accepted.
	cursorVersion = 1
)

var (
	dateRE   = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	digitsRE = regexp.MustCompile(`^[0-9]+$`)
)

// PageParams are the raw query parameters of a statement or history request. They are validated in the order
// given in architecture 12.6.
type PageParams struct {
	From   string
	To     string
	Limit  string
	Cursor string
}

// cursorWire is the cursor's JSON form. Fields are pointers so that a missing field is detected rather than read as
// zero. The cursor is not signed (architecture 12.6): the ownership checks, not the cursor, grant access.
type cursorWire struct {
	V     *int       `json:"v"`
	A     *uuid.UUID `json:"a"`
	F     *int64     `json:"f"`
	T     *int64     `json:"t"`
	After *int64     `json:"after"`
	From  string     `json:"from,omitempty"`
	To    string     `json:"to,omitempty"`
	AsOf  string     `json:"as_of"`
}

// window is the snapshot a series reads from: entries of the account with f < seq <= t, after the position after.
type window struct {
	account  uuid.UUID
	f, t     int64
	after    int64
	from, to string
	asOf     time.Time
}

// StatementItem is one posted entry of an account, with the running balance after it.
type StatementItem struct {
	TransactionID     uuid.UUID `json:"transaction_id"`
	Reference         string    `json:"reference"`
	Kind              string    `json:"kind"`
	Direction         string    `json:"direction"`
	AmountMinor       int64     `json:"amount_minor"`
	Currency          string    `json:"currency"`
	PostedAt          time.Time `json:"posted_at"`
	BalanceAfterMinor int64     `json:"balance_after_minor"`
}

// Statement is one page of an account statement (architecture 12.4).
type Statement struct {
	AccountID  uuid.UUID       `json:"account_id"`
	Currency   string          `json:"currency"`
	Opening    int64           `json:"opening_balance_minor"`
	Closing    int64           `json:"closing_balance_minor"`
	AsOf       time.Time       `json:"as_of"`
	Items      []StatementItem `json:"items"`
	NextCursor string          `json:"next_cursor,omitempty"`
}

// HistoryItem is one posted entry of an account, without balances (architecture 12.5).
type HistoryItem struct {
	TransactionID uuid.UUID `json:"transaction_id"`
	Reference     string    `json:"reference"`
	Kind          string    `json:"kind"`
	Direction     string    `json:"direction"`
	AmountMinor   int64     `json:"amount_minor"`
	Currency      string    `json:"currency"`
	PostedAt      time.Time `json:"posted_at"`
}

// History is one page of account history.
type History struct {
	AccountID  uuid.UUID     `json:"account_id"`
	AsOf       time.Time     `json:"as_of"`
	Items      []HistoryItem `json:"items"`
	NextCursor string        `json:"next_cursor,omitempty"`
}

// Statement returns one page of an account statement for the caller.
func (s *Service) Statement(ctx context.Context, actor, account uuid.UUID, p PageParams) (Statement, error) {
	acct, w, limit, err := s.resolve(ctx, actor, account, p)
	if err != nil {
		return Statement{}, err
	}
	rows, more, err := s.page(ctx, &w, limit)
	if err != nil {
		return Statement{}, err
	}
	opening, err := s.balanceAt(ctx, w.f, account)
	if err != nil {
		return Statement{}, err
	}
	closing, err := s.balanceAt(ctx, w.t, account)
	if err != nil {
		return Statement{}, err
	}
	items := make([]StatementItem, 0, len(rows))
	for _, r := range rows {
		items = append(items, StatementItem{
			TransactionID: r.TransactionID, Reference: r.Reference, Kind: r.Kind, Direction: r.Direction,
			AmountMinor: r.AmountMinor, Currency: r.Currency, PostedAt: r.PostedAt,
			BalanceAfterMinor: r.BalanceAfterMinor.Int64,
		})
	}
	out := Statement{
		AccountID: account, Currency: acct.Currency, Opening: opening, Closing: closing,
		AsOf: w.asOf, Items: items,
	}
	if more {
		if out.NextCursor, err = encodeCursor(w); err != nil {
			return Statement{}, internal("encode cursor", err)
		}
	}
	return out, nil
}

// History returns one page of an account's transactions for the caller, without balances.
func (s *Service) History(ctx context.Context, actor, account uuid.UUID, p PageParams) (History, error) {
	_, w, limit, err := s.resolve(ctx, actor, account, p)
	if err != nil {
		return History{}, err
	}
	rows, more, err := s.page(ctx, &w, limit)
	if err != nil {
		return History{}, err
	}
	items := make([]HistoryItem, 0, len(rows))
	for _, r := range rows {
		items = append(items, HistoryItem{
			TransactionID: r.TransactionID, Reference: r.Reference, Kind: r.Kind, Direction: r.Direction,
			AmountMinor: r.AmountMinor, Currency: r.Currency, PostedAt: r.PostedAt,
		})
	}
	out := History{AccountID: account, AsOf: w.asOf, Items: items}
	if more {
		if out.NextCursor, err = encodeCursor(w); err != nil {
			return History{}, internal("encode cursor", err)
		}
	}
	return out, nil
}

// resolve runs the request checks in the order of architecture 12.6 and returns the window to read.
func (s *Service) resolve(ctx context.Context, actor, account uuid.UUID, p PageParams) (Account, window, int, error) {
	// Step 2. Ownership comes before any other input is examined, so a non-owner learns nothing about dates or
	// cursors on someone else's account.
	acct, err := s.GetAccount(ctx, actor, account)
	if err != nil {
		return Account{}, window{}, 0, err
	}

	// Step 3. Dates are strict YYYY-MM-DD, real calendar dates, and from <= to.
	fromD, hasFrom, err := parseDate(p.From)
	if err != nil {
		return Account{}, window{}, 0, err
	}
	toD, hasTo, err := parseDate(p.To)
	if err != nil {
		return Account{}, window{}, 0, err
	}
	if hasFrom && hasTo && fromD.After(toD) {
		return Account{}, window{}, 0, newErr(http.StatusUnprocessableEntity, "INVALID_DATE_RANGE",
			"from must not be after to.")
	}

	// Step 4. Page size.
	limit, err := pageLimit(p.Limit)
	if err != nil {
		return Account{}, window{}, 0, err
	}

	// Steps 5 to 8, or the first-request path when there is no cursor.
	if p.Cursor == "" {
		fromTS := pgtype.Timestamptz{}
		if hasFrom {
			fromTS = pgtype.Timestamptz{Time: fromD, Valid: true}
		}
		toTS := pgtype.Timestamptz{}
		if hasTo {
			toTS = pgtype.Timestamptz{Time: toD.AddDate(0, 0, 1), Valid: true}
		}
		b, err := s.q.StatementBounds(ctx, db.StatementBoundsParams{FromTs: fromTS, ToExclTs: toTS, AccountID: account})
		if err != nil {
			return Account{}, window{}, 0, internal("statement bounds", err)
		}
		return acct, window{account: account, f: b.F, t: b.T, after: b.F, from: p.From, to: p.To,
			asOf: time.Now().UTC()}, limit, nil
	}

	c, err := decodeCursor(p.Cursor)
	if err != nil {
		return Account{}, window{}, 0, err
	}
	if *c.A != account {
		return Account{}, window{}, 0, invalidCursor()
	}
	if *c.F < 0 || *c.F > *c.After || *c.After > *c.T {
		return Account{}, window{}, 0, invalidCursor()
	}
	if hasFrom && p.From != c.From {
		return Account{}, window{}, 0, invalidCursor()
	}
	if hasTo && p.To != c.To {
		return Account{}, window{}, 0, invalidCursor()
	}
	asOf, err := time.Parse(time.RFC3339Nano, c.AsOf)
	if err != nil {
		return Account{}, window{}, 0, invalidCursor()
	}
	return acct, window{account: account, f: *c.F, t: *c.T, after: *c.After, from: c.From, to: c.To,
		asOf: asOf}, limit, nil
}

// page reads up to limit entries after the window's position. It reports whether another page exists and moves
// the window past the last returned entry.
func (s *Service) page(ctx context.Context, w *window, limit int) ([]db.AccountEntriesPageRow, bool, error) {
	rows, err := s.q.AccountEntriesPage(ctx, db.AccountEntriesPageParams{
		AccountID: w.account, AfterSeq: w.after, ToSeq: w.t, PageLimit: int32(limit + 1),
	})
	if err != nil {
		return nil, false, internal("account entries", err)
	}
	more := len(rows) > limit
	if more {
		rows = rows[:limit]
	}
	if len(rows) > 0 {
		w.after = rows[len(rows)-1].Seq.Int64
	}
	return rows, more, nil
}

// balanceAt returns the account's balance after the entry with the given seq, or 0 for the empty position.
func (s *Service) balanceAt(ctx context.Context, seq int64, account uuid.UUID) (int64, error) {
	if seq == 0 {
		return 0, nil
	}
	b, err := s.q.BalanceAfterSeq(ctx, db.BalanceAfterSeqParams{Seq: seq, AccountID: account})
	if err != nil {
		return 0, internal("balance at window bound", err)
	}
	if !b.Valid {
		return 0, internal("balance at window bound", errors.New("entry has no balance"))
	}
	return b.Int64, nil
}

// encodeCursor produces the opaque token for the next page.
func encodeCursor(w window) (string, error) {
	v := cursorVersion
	f, t, after := w.f, w.t, w.after
	raw, err := json.Marshal(cursorWire{
		V: &v, A: &w.account, F: &f, T: &t, After: &after,
		From: w.from, To: w.to, AsOf: w.asOf.Format(time.RFC3339Nano),
	})
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// decodeCursor checks steps 5 and the structure of step 5: length, base64url, strict JSON, version 1, and all
// required fields present.
func decodeCursor(raw string) (cursorWire, error) {
	if len(raw) > maxCursorBytes {
		return cursorWire{}, invalidCursor()
	}
	body, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return cursorWire{}, invalidCursor()
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	var c cursorWire
	if err := dec.Decode(&c); err != nil {
		return cursorWire{}, invalidCursor()
	}
	if _, err := dec.Token(); err != io.EOF {
		return cursorWire{}, invalidCursor()
	}
	if c.V == nil || *c.V != cursorVersion || c.A == nil || c.F == nil || c.T == nil || c.After == nil {
		return cursorWire{}, invalidCursor()
	}
	if c.From != "" {
		if _, err := validDate(c.From); err != nil {
			return cursorWire{}, invalidCursor()
		}
	}
	if c.To != "" {
		if _, err := validDate(c.To); err != nil {
			return cursorWire{}, invalidCursor()
		}
	}
	return c, nil
}

func invalidCursor() error {
	return newErr(http.StatusBadRequest, "INVALID_CURSOR", "The cursor is not valid for this request.")
}

// parseDate reads an optional date parameter. It reports whether one was supplied.
func parseDate(raw string) (time.Time, bool, error) {
	if raw == "" {
		return time.Time{}, false, nil
	}
	d, err := validDate(raw)
	if err != nil {
		return time.Time{}, false, err
	}
	return d, true, nil
}

func validDate(raw string) (time.Time, error) {
	if !dateRE.MatchString(raw) {
		return time.Time{}, newErr(http.StatusBadRequest, "INVALID_DATE", "Dates must be YYYY-MM-DD.")
	}
	d, err := time.Parse(time.DateOnly, raw)
	if err != nil {
		return time.Time{}, newErr(http.StatusBadRequest, "INVALID_DATE", "Dates must be YYYY-MM-DD.")
	}
	return d, nil
}

func pageLimit(raw string) (int, error) {
	if raw == "" {
		return defaultPageSize, nil
	}
	if digitsRE.MatchString(raw) {
		if n, err := strconv.Atoi(raw); err == nil && n >= 1 && n <= maxPageSize {
			return n, nil
		}
	}
	return 0, newErr(http.StatusBadRequest, "INVALID_LIMIT", "limit must be an integer from 1 to 200.")
}

// ---- transaction detail ----------------------------------------------------

// TransactionEntry is one leg of a transaction as an involved caller may see it. Legs on accounts the caller does
// not own show only direction and amount. Their account ID and balance are withheld.
type TransactionEntry struct {
	Direction          string     `json:"direction"`
	AmountMinor        int64      `json:"amount_minor"`
	SettlementClearing bool       `json:"settlement_clearing,omitempty"`
	AccountID          *uuid.UUID `json:"account_id,omitempty"`
	BalanceAfterMinor  *int64     `json:"balance_after_minor,omitempty"`
	Counterparty       bool       `json:"counterparty,omitempty"`
}

// AuditSummary is one audit event for a transaction. The request ID is not exposed.
type AuditSummary struct {
	EventType  string    `json:"event_type"`
	OccurredAt time.Time `json:"occurred_at"`
}

// TransactionDetail is a posted transaction with its legs, reversal links, and audit summary.
type TransactionDetail struct {
	Journal
	ReversedBy []uuid.UUID        `json:"reversed_by"`
	Entries    []TransactionEntry `json:"entries"`
	Audit      []AuditSummary     `json:"audit"`
}

// TransactionDetail returns a transaction if the caller owns an account it touches. Otherwise it is not found,
// whether or not the transaction exists (architecture 12.5).
func (s *Service) TransactionDetail(ctx context.Context, actor, id uuid.UUID) (TransactionDetail, error) {
	if err := s.requireInvolved(ctx, actor, id); err != nil {
		return TransactionDetail{}, err
	}
	j, err := s.JournalFor(ctx, id, nil)
	if err != nil {
		return TransactionDetail{}, err
	}
	reversed, err := s.q.ReversalsOf(ctx, id)
	if err != nil {
		return TransactionDetail{}, internal("reversals of", err)
	}
	legs, err := s.q.TransactionEntries(ctx, id)
	if err != nil {
		return TransactionDetail{}, internal("transaction entries", err)
	}
	entries := make([]TransactionEntry, 0, len(legs))
	for _, leg := range legs {
		e := TransactionEntry{Direction: leg.Direction, AmountMinor: leg.AmountMinor}
		if !leg.AccountID.Valid {
			e.SettlementClearing = true
			entries = append(entries, e)
			continue
		}
		owned, err := s.owns(ctx, actor, leg.AccountID.Bytes)
		if err != nil {
			return TransactionDetail{}, err
		}
		if !owned {
			e.Counterparty = true
			entries = append(entries, e)
			continue
		}
		acct := uuid.UUID(leg.AccountID.Bytes)
		e.AccountID = &acct
		if leg.BalanceAfterMinor.Valid {
			b := leg.BalanceAfterMinor.Int64
			e.BalanceAfterMinor = &b
		}
		entries = append(entries, e)
	}
	audit, err := s.q.TransactionAudit(ctx, id)
	if err != nil {
		return TransactionDetail{}, internal("transaction audit", err)
	}
	summary := make([]AuditSummary, 0, len(audit))
	for _, a := range audit {
		summary = append(summary, AuditSummary{EventType: a.EventType, OccurredAt: a.OccurredAt})
	}
	if reversed == nil {
		reversed = []uuid.UUID{}
	}
	return TransactionDetail{Journal: j, ReversedBy: reversed, Entries: entries, Audit: summary}, nil
}

// requireInvolved returns not found unless the caller owns at least one account the transaction touches.
func (s *Service) requireInvolved(ctx context.Context, actor, transaction uuid.UUID) error {
	ok, err := s.q.CallerInvolvedInTransaction(ctx, db.CallerInvolvedInTransactionParams{
		TransactionID: transaction, CustomerID: actor,
	})
	if err != nil {
		return internal("transaction involvement", err)
	}
	if !ok {
		return notFound()
	}
	return nil
}

// owns reports whether the caller owns the account.
func (s *Service) owns(ctx context.Context, actor uuid.UUID, account [16]byte) (bool, error) {
	row, err := s.q.GetAccount(ctx, uuid.UUID(account))
	if err != nil {
		return false, internal("owner of leg account", err)
	}
	return row.CustomerID == actor, nil
}
