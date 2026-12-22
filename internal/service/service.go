// Package service holds the use cases. It owns the ownership pre-checks, the money-moving call into the database,
// the retry policy for deadlocks and serialization failures, and the mapping from database errors to API errors.
// It never writes ledger tables directly. Every write goes through a database function (architecture 5, 7).
package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"core-banking-ledger-engine/internal/ledger"
	"core-banking-ledger-engine/internal/observability"
	"core-banking-ledger-engine/internal/store/db"
)

// Error is an API-level failure. Status, Code, and Message are what the client sees. Cause is for logs only
// and is never serialized.
type Error struct {
	Status  int
	Code    string
	Message string
	Cause   error
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

// Unwrap exposes the cause to errors.Is and errors.As.
func (e *Error) Unwrap() error { return e.Cause }

func newErr(status int, code, msg string) *Error {
	return &Error{Status: status, Code: code, Message: msg}
}

// Outcome is the result of a money-moving request, as returned by submit_money_request.
type Outcome struct {
	Status    string // COMPLETED, REJECTED, or KEY_REUSED
	Replayed  bool
	JournalID uuid.UUID // zero unless COMPLETED
	ErrorCode string    // SQLSTATE, for REJECTED
}

// Recorder receives the service's operational events. Implementations must use bounded labels only (architecture 14).
// observability.Metrics implements it.
type Recorder interface {
	// Posting is the first execution of a money request: kind, COMPLETED or REJECTED, and the stored code if any.
	Posting(kind, outcome, code string)
	// Idempotency is how a money request met the idempotency table: new, replayed, or key_reused.
	Idempotency(outcome string)
	// Retry is one retried database call, by SQLSTATE.
	Retry(sqlstate string)
	// Invariant is a failure that should never occur on a posting path.
	Invariant(code string)
}

type noRecorder struct{}

func (noRecorder) Posting(string, string, string) {}
func (noRecorder) Idempotency(string)             {}
func (noRecorder) Retry(string)                   {}
func (noRecorder) Invariant(string)               {}

// Service is the application's use-case layer.
type Service struct {
	pool *pgxpool.Pool
	q    *db.Queries
	rec  Recorder
	// backoff is the base delay between retries. Tests shorten it.
	backoff time.Duration
}

// Option configures a Service.
type Option func(*Service)

// WithRecorder sends operational events to r.
func WithRecorder(r Recorder) Option {
	return func(s *Service) { s.rec = r }
}

// New builds a Service over a pool connected as ledger_app.
func New(pool *pgxpool.Pool, opts ...Option) *Service {
	s := &Service{pool: pool, q: db.New(pool), rec: noRecorder{}, backoff: 10 * time.Millisecond}
	for _, o := range opts {
		o(s)
	}
	return s
}

// Ping reports whether the database answers. Used by readiness.
func (s *Service) Ping(ctx context.Context) error { return s.pool.Ping(ctx) }

var idempotencyKeyRE = regexp.MustCompile(`^[!-~]{1,255}$`)

// maxAttempts bounds retries for deadlock and serialization failures (architecture 6.4).
const maxAttempts = 3

// ---- customers -------------------------------------------------------------

// Customer is a customer record as the API exposes it.
type Customer struct {
	ID       uuid.UUID `json:"id"`
	FullName string    `json:"full_name"`
	Email    string    `json:"email"`
}

// CreateCustomer inserts a customer. Creation is not idempotent: a duplicate email returns 409 (architecture 7.1).
func (s *Service) CreateCustomer(ctx context.Context, fullName, email string) (Customer, error) {
	fullName = strings.TrimSpace(fullName)
	email = strings.ToLower(strings.TrimSpace(email))
	if fullName == "" || len(fullName) > 200 {
		return Customer{}, newErr(http.StatusBadRequest, "INVALID_REQUEST", "full_name must be 1 to 200 characters.")
	}
	if !strings.Contains(email, "@") || len(email) > 254 {
		return Customer{}, newErr(http.StatusBadRequest, "INVALID_REQUEST", "email is not valid.")
	}
	row, err := s.q.InsertCustomer(ctx, db.InsertCustomerParams{FullName: fullName, Email: email})
	if err != nil {
		if pgCode(err) == "23505" {
			return Customer{}, newErr(http.StatusConflict, "EMAIL_EXISTS", "A customer with this email already exists.")
		}
		return Customer{}, internal("insert customer", err)
	}
	return Customer{ID: row.ID, FullName: row.FullName, Email: row.Email}, nil
}

// GetCustomer returns the caller's own customer record. Any other ID is 404 (architecture 8.2).
func (s *Service) GetCustomer(ctx context.Context, actor, id uuid.UUID) (Customer, error) {
	if actor != id {
		return Customer{}, notFound()
	}
	row, err := s.q.GetCustomer(ctx, id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Customer{}, notFound()
		}
		return Customer{}, internal("get customer", err)
	}
	return Customer{ID: row.ID, FullName: row.FullName, Email: row.Email}, nil
}

// ---- accounts --------------------------------------------------------------

// Account is an account as the API exposes it.
type Account struct {
	ID            uuid.UUID  `json:"account_id"`
	AccountNumber string     `json:"account_number"`
	Currency      string     `json:"currency"`
	Status        string     `json:"status"`
	BalanceMinor  int64      `json:"balance_minor"`
	ClosedAt      *time.Time `json:"closed_at,omitempty"`
	customerID    uuid.UUID
}

// CreateAccount creates a zero-balance account for the caller. Not idempotent (architecture 7.1).
func (s *Service) CreateAccount(ctx context.Context, actor uuid.UUID, currency string) (Account, error) {
	if _, err := ledger.LookupCurrency(currency); err != nil {
		return Account{}, newErr(http.StatusUnprocessableEntity, "CURRENCY_MISMATCH", "Currency is not supported.")
	}
	raw, err := s.q.CreateAccount(ctx, db.CreateAccountParams{
		PActor: actor, PCustomer: actor, PCurrency: currency,
	})
	if err != nil {
		return Account{}, mapFunctionError("create account", err)
	}
	var out struct {
		AccountID     uuid.UUID `json:"account_id"`
		AccountNumber string    `json:"account_number"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return Account{}, internal("decode create_account", err)
	}
	return Account{ID: out.AccountID, AccountNumber: out.AccountNumber, Currency: currency, Status: "ACTIVE", customerID: actor}, nil
}

// GetAccount returns an account the caller owns. Other accounts are 404.
func (s *Service) GetAccount(ctx context.Context, actor, id uuid.UUID) (Account, error) {
	row, err := s.q.GetAccount(ctx, id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Account{}, notFound()
		}
		return Account{}, internal("get account", err)
	}
	if row.CustomerID != actor {
		return Account{}, notFound()
	}
	return Account{
		ID: row.ID, AccountNumber: strings.TrimSpace(row.AccountNumber), Currency: strings.TrimSpace(row.Currency),
		Status: row.Status, BalanceMinor: row.BalanceMinor, ClosedAt: timePtr(row.ClosedAt), customerID: row.CustomerID,
	}, nil
}

// ChangeStatus applies a status transition. Requesting the current status returns it unchanged with no audit event.
func (s *Service) ChangeStatus(ctx context.Context, actor, accountID uuid.UUID, to, requestID string) (string, error) {
	if _, err := s.GetAccount(ctx, actor, accountID); err != nil {
		return "", err
	}
	status, err := s.q.ChangeAccountStatus(ctx, db.ChangeAccountStatusParams{
		PActor: actor, PAccount: accountID, PTo: to, PRequestID: requestID,
	})
	if err != nil {
		switch pgCode(err) {
		case "LG018":
			return "", newErr(http.StatusConflict, "INVALID_TRANSITION", "This status change is not allowed.")
		case "LG019":
			return "", newErr(http.StatusConflict, "ACCOUNT_NOT_EMPTY", "The balance must be zero before the account can close.")
		case "LG015":
			return "", notFound()
		}
		return "", mapFunctionError("change status", err)
	}
	return status, nil
}

// ---- money-moving requests -------------------------------------------------

// Entry is one leg of a posting, in the shape submit_money_request expects.
type Entry struct {
	LedgerAccountID uuid.UUID  `json:"ledger_account_id"`
	AccountID       *uuid.UUID `json:"account_id"`
	Direction       string     `json:"direction"`
	Amount          int64      `json:"amount_minor"`
}

// precheck validates a money request's syntax and ownership before any database call. Nothing is stored for these
// failures (architecture 7.4).
func (s *Service) precheckKeyAndAmount(key string, amount int64) error {
	if !idempotencyKeyRE.MatchString(key) {
		return newErr(http.StatusBadRequest, "INVALID_IDEMPOTENCY_KEY", "Idempotency-Key must be 1 to 255 printable ASCII characters.")
	}
	if amount < ledger.AmountMin || amount > ledger.AmountMax {
		return newErr(http.StatusUnprocessableEntity, "INVALID_AMOUNT", "amount_minor must be between 1 and 10^12.")
	}
	return nil
}

// Deposit credits an account from settlement clearing.
func (s *Service) Deposit(ctx context.Context, actor, accountID uuid.UUID, key, currency string,
	amount int64, description, requestID string) (Outcome, *Account, error) {
	if err := s.precheckKeyAndAmount(key, amount); err != nil {
		return Outcome{}, nil, err
	}
	acct, err := s.ownedAccount(ctx, actor, accountID, currency)
	if err != nil {
		return Outcome{}, nil, err
	}
	clearing, err := s.clearing(ctx)
	if err != nil {
		return Outcome{}, nil, err
	}
	entries := []Entry{
		{LedgerAccountID: clearing, AccountID: nil, Direction: "DEBIT", Amount: amount},
		{LedgerAccountID: acct.ledgerID, AccountID: &accountID, Direction: "CREDIT", Amount: amount},
	}
	out, err := s.submit(ctx, actor, key, "DEPOSIT", description, nil, "", entries, requestID)
	return out, &acct.Account, err
}

// Withdraw debits an account to settlement clearing.
func (s *Service) Withdraw(ctx context.Context, actor, accountID uuid.UUID, key, currency string,
	amount int64, description, requestID string) (Outcome, *Account, error) {
	if err := s.precheckKeyAndAmount(key, amount); err != nil {
		return Outcome{}, nil, err
	}
	acct, err := s.ownedAccount(ctx, actor, accountID, currency)
	if err != nil {
		return Outcome{}, nil, err
	}
	clearing, err := s.clearing(ctx)
	if err != nil {
		return Outcome{}, nil, err
	}
	entries := []Entry{
		{LedgerAccountID: acct.ledgerID, AccountID: &accountID, Direction: "DEBIT", Amount: amount},
		{LedgerAccountID: clearing, AccountID: nil, Direction: "CREDIT", Amount: amount},
	}
	out, err := s.submit(ctx, actor, key, "WITHDRAWAL", description, nil, "", entries, requestID)
	return out, &acct.Account, err
}

// Transfer moves money from the caller's source account to a destination account.
func (s *Service) Transfer(ctx context.Context, actor, source, destination uuid.UUID, key, currency string,
	amount int64, description, requestID string) (Outcome, *Account, error) {
	if err := s.precheckKeyAndAmount(key, amount); err != nil {
		return Outcome{}, nil, err
	}
	if source == destination {
		return Outcome{}, nil, newErr(http.StatusUnprocessableEntity, "SELF_TRANSFER_NOT_ALLOWED",
			"Source and destination must be different accounts.")
	}
	src, err := s.ownedAccount(ctx, actor, source, currency)
	if err != nil {
		return Outcome{}, nil, err
	}
	dst, err := s.q.GetAccount(ctx, destination)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Outcome{}, nil, notFound()
		}
		return Outcome{}, nil, internal("get destination", err)
	}
	if strings.TrimSpace(dst.Currency) != currency {
		return Outcome{}, nil, newErr(http.StatusUnprocessableEntity, "CURRENCY_MISMATCH",
			"Source and destination currencies must match.")
	}
	dstLedger, err := s.ledgerAccountOf(ctx, destination)
	if err != nil {
		return Outcome{}, nil, err
	}
	entries := []Entry{
		{LedgerAccountID: src.ledgerID, AccountID: &source, Direction: "DEBIT", Amount: amount},
		{LedgerAccountID: dstLedger, AccountID: &destination, Direction: "CREDIT", Amount: amount},
	}
	out, err := s.submit(ctx, actor, key, "TRANSFER", description, nil, "", entries, requestID)
	return out, &src.Account, err
}

// Reverse posts a compensating transaction for an original (architecture 11). The reason is required.
func (s *Service) Reverse(ctx context.Context, actor, original uuid.UUID, key, reason, requestID string) (Outcome, error) {
	// Ownership first: a caller who is not involved learns nothing about the original (architecture 8.2, 12.5).
	if err := s.requireInvolved(ctx, actor, original); err != nil {
		return Outcome{}, err
	}
	if err := s.precheckKeyAndAmount(key, ledger.AmountMin); err != nil {
		return Outcome{}, err
	}
	reason = strings.TrimSpace(reason)
	if reason == "" || len(reason) > 280 {
		return Outcome{}, newErr(http.StatusBadRequest, "INVALID_REQUEST", "reason must be 1 to 280 characters.")
	}
	return s.submit(ctx, actor, key, "REVERSAL", "", &original, reason, nil, requestID)
}

// submit runs submit_money_request. It retries deadlocks and serialization failures with the same key.
// Business rejections come back as an Outcome. Every other failure is returned as an error.
func (s *Service) submit(ctx context.Context, actor uuid.UUID, key, kind, description string,
	reversalOf *uuid.UUID, reversalReason string, entries []Entry, requestID string) (Outcome, error) {
	params := db.SubmitMoneyRequestParams{
		Actor:          actor,
		IdempotencyKey: key,
		RequestID:      requestID,
		Kind:           kind,
		Currency:       pgtype.Text{Valid: kind != "REVERSAL", String: ledger.NGN.Code},
		Description:    pgtype.Text{Valid: description != "", String: description},
		ReversalReason: pgtype.Text{Valid: reversalReason != "", String: reversalReason},
	}
	if reversalOf != nil {
		params.ReversalOf = pgtype.UUID{Valid: true, Bytes: *reversalOf}
	}
	if entries != nil {
		raw, err := json.Marshal(entries)
		if err != nil {
			return Outcome{}, internal("marshal entries", err)
		}
		params.Entries = raw
	}

	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		raw, err := s.q.SubmitMoneyRequest(ctx, params)
		if err == nil {
			out, perr := parseOutcome(raw)
			if perr == nil {
				s.record(kind, out)
			}
			return out, perr
		}
		lastErr = err
		if !retryable(err) {
			break
		}
		s.rec.Retry(pgCode(err))
		if attempt < maxAttempts {
			if err := s.sleep(ctx, attempt); err != nil {
				return Outcome{}, newErr(http.StatusServiceUnavailable, "UNAVAILABLE", "The request could not be completed. Retry it.")
			}
		}
	}
	if retryable(lastErr) {
		return Outcome{}, newErr(http.StatusServiceUnavailable, "CONTENTION", "The ledger is busy. Retry the request.")
	}
	if c := pgCode(lastErr); observability.IsInvariantCode(c) {
		s.rec.Invariant(c)
	}
	return Outcome{}, mapFunctionError("submit money request", lastErr)
}

// record counts a money request's outcome. A replay or key reuse is an idempotency event only. Only the first
// execution counts as a posting, so replays do not inflate posting totals.
func (s *Service) record(kind string, out Outcome) {
	switch {
	case out.Status == "KEY_REUSED":
		s.rec.Idempotency("key_reused")
	case out.Replayed:
		s.rec.Idempotency("replayed")
	default:
		s.rec.Idempotency("new")
		s.rec.Posting(kind, out.Status, out.ErrorCode)
	}
}

func parseOutcome(raw []byte) (Outcome, error) {
	var out struct {
		Status    string     `json:"status"`
		Replayed  bool       `json:"replayed"`
		Journal   *uuid.UUID `json:"journal_transaction_id"`
		ErrorCode *string    `json:"error_code"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return Outcome{}, internal("decode outcome", err)
	}
	res := Outcome{Status: out.Status, Replayed: out.Replayed}
	if out.Journal != nil {
		res.JournalID = *out.Journal
	}
	if out.ErrorCode != nil {
		res.ErrorCode = *out.ErrorCode
	}
	return res, nil
}

// ---- journal view ----------------------------------------------------------

// Journal is the replayable view of a posted transaction. Replays rebuild the response from this, so the body
// matches the original (architecture 13, rule R1).
type Journal struct {
	ID           uuid.UUID  `json:"transaction_id"`
	Reference    string     `json:"reference"`
	Kind         string     `json:"kind"`
	Currency     string     `json:"currency"`
	AmountMinor  int64      `json:"amount_minor"`
	Description  *string    `json:"description,omitempty"`
	PostedAt     time.Time  `json:"posted_at"`
	ReversalOf   *uuid.UUID `json:"reversal_of,omitempty"`
	AccountID    *uuid.UUID `json:"account_id,omitempty"`
	BalanceAfter *int64     `json:"balance_after_minor,omitempty"`
}

// JournalFor returns the journal view. When account is set, it adds that account's balance_after.
func (s *Service) JournalFor(ctx context.Context, id uuid.UUID, account *uuid.UUID) (Journal, error) {
	row, err := s.q.GetJournalView(ctx, id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Journal{}, notFound()
		}
		return Journal{}, internal("get journal", err)
	}
	j := Journal{
		ID: row.ID, Reference: row.Reference, Kind: row.Kind, Currency: strings.TrimSpace(row.Currency),
		AmountMinor: row.AmountMinor, PostedAt: row.PostedAt,
	}
	if row.Description.Valid {
		d := row.Description.String
		j.Description = &d
	}
	if row.ReversalOfID.Valid {
		r := uuid.UUID(row.ReversalOfID.Bytes)
		j.ReversalOf = &r
	}
	if account != nil {
		bal, err := s.q.GetEntryBalanceAfter(ctx, db.GetEntryBalanceAfterParams{
			JournalTransactionID: id, AccountID: pgtype.UUID{Valid: true, Bytes: *account},
		})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return Journal{}, internal("get balance after", err)
		}
		if err == nil && bal.Valid {
			b := bal.Int64
			j.AccountID = account
			j.BalanceAfter = &b
		}
	}
	return j, nil
}

// ---- helpers ---------------------------------------------------------------

type ownedRow struct {
	Account
	ledgerID uuid.UUID
}

// ownedAccount loads an account the caller owns and checks it is in the requested currency.
func (s *Service) ownedAccount(ctx context.Context, actor, id uuid.UUID, currency string) (ownedRow, error) {
	row, err := s.q.GetAccount(ctx, id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ownedRow{}, notFound()
		}
		return ownedRow{}, internal("get account", err)
	}
	if row.CustomerID != actor {
		return ownedRow{}, notFound()
	}
	if strings.TrimSpace(row.Currency) != currency {
		return ownedRow{}, newErr(http.StatusUnprocessableEntity, "CURRENCY_MISMATCH",
			"Request currency does not match the account currency.")
	}
	ledgerID, err := s.ledgerAccountOf(ctx, id)
	if err != nil {
		return ownedRow{}, err
	}
	return ownedRow{
		Account: Account{
			ID: row.ID, AccountNumber: strings.TrimSpace(row.AccountNumber), Currency: strings.TrimSpace(row.Currency),
			Status: row.Status, BalanceMinor: row.BalanceMinor, ClosedAt: timePtr(row.ClosedAt), customerID: row.CustomerID,
		},
		ledgerID: ledgerID,
	}, nil
}

// ledgerAccountOf returns the customer-owned ledger account for an account. Entries must name it.
func (s *Service) ledgerAccountOf(ctx context.Context, id uuid.UUID) (uuid.UUID, error) {
	var ledgerID uuid.UUID
	err := s.pool.QueryRow(ctx, `SELECT ledger_account_id FROM ledger.accounts WHERE id = $1`, id).Scan(&ledgerID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return uuid.Nil, notFound()
		}
		return uuid.Nil, internal("ledger account of account", err)
	}
	return ledgerID, nil
}

func (s *Service) clearing(ctx context.Context) (uuid.UUID, error) {
	id, err := s.q.GetClearingLedgerID(ctx)
	if err != nil {
		return uuid.Nil, internal("clearing account", err)
	}
	return id, nil
}

// sleep waits for a jittered backoff, or returns early when ctx ends.
func (s *Service) sleep(ctx context.Context, attempt int) error {
	d := s.backoff * time.Duration(attempt) * time.Duration(1+rand.IntN(3))
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func retryable(err error) bool {
	c := pgCode(err)
	return c == "40P01" || c == "40001"
}

// mapFunctionError turns a database error from a function into an API error. Business codes map to their API
// status. Anything unexpected becomes an internal error, which is logged by the caller and never shown.
func mapFunctionError(op string, err error) error {
	if err == nil {
		return nil
	}
	if apiErr, ok := ledger.ClassifyValidation(pgCode(err)); ok {
		return newErr(apiErr.Status, apiErr.Code, "The request was not accepted.")
	}
	if apiErr, ok := ledger.ClassifyStored(pgCode(err)); ok {
		return newErr(apiErr.Status, apiErr.Code, "The request was not accepted.")
	}
	if unavailable(err) {
		return newErr(http.StatusServiceUnavailable, "UNAVAILABLE", "The request could not be completed. Retry it.")
	}
	return internal(op, err)
}

// unavailable reports failures where the database did not answer in time or at all: a timeout, a cancelled statement,
// a lock wait that timed out, an administrator shutdown, a connection error, or a connection that closed mid-call. The
// client cannot tell whether a money request committed, so the answer is 503 and a retry with the same key
// (architecture 7).
//
// 55P03 (lock_timeout) belongs here, not in 500. Many requests queued on one hot account row is ordinary contention,
// and the statement was aborted, so nothing was stored. It is a different code from CONTENTION, which means deadlock
// retries were exhausted. Keeping them apart lets a test assert that no deadlock reaches a client.
func unavailable(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	code := pgCode(err)
	if code == "57014" || code == "55P03" || strings.HasPrefix(code, "57P") || strings.HasPrefix(code, "08") {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

func internal(op string, err error) error {
	if unavailable(err) {
		return &Error{Status: http.StatusServiceUnavailable, Code: "UNAVAILABLE",
			Message: "The request could not be completed. Retry it.", Cause: err}
	}
	return &Error{Status: http.StatusInternalServerError, Code: "INTERNAL",
		Message: fmt.Sprintf("An unexpected error occurred (%s).", op), Cause: err}
}

func notFound() error {
	return newErr(http.StatusNotFound, "NOT_FOUND", "The requested resource was not found.")
}

func pgCode(err error) string {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.Code
	}
	return ""
}

func timePtr(t pgtype.Timestamptz) *time.Time {
	if !t.Valid {
		return nil
	}
	v := t.Time
	return &v
}
