// Package ledger holds the pure accounting rules: money bounds, posting shape, balance arithmetic,
// account status transitions, and the mapping from database error codes to API errors.
// It performs no I/O. The database enforces the same rules again under locks (architecture 5.6, 5.4).
package ledger

import (
	"errors"
	"fmt"
)

// Bounds shared with the database CHECK constraints (architecture 9, decision D28).
const (
	AmountMin  int64 = 1
	AmountMax  int64 = 1_000_000_000_000  // 10^12 minor units per entry
	BalanceMax int64 = 10_000_000_000_000 // 10^13 minor units per account
	EntriesMin       = 2
	EntriesMax       = 10
)

// Direction is the side of an entry.
type Direction string

const (
	Debit  Direction = "DEBIT"
	Credit Direction = "CREDIT"
)

// Sentinel errors. Each maps to one LG code in the database (architecture 5.6).
var (
	ErrAmountOutOfRange    = errors.New("entry amount outside 1 to 10^12")      // LG032
	ErrEntryCount          = errors.New("entry count outside 2 to 10")          // LG031
	ErrUnbalanced          = errors.New("debits and credits differ")            // LG014
	ErrDuplicateAccount    = errors.New("two customer entries for one account") // LG014
	ErrInsufficientFunds   = errors.New("insufficient funds")                   // LG012
	ErrBalanceLimit        = errors.New("balance would exceed the maximum")     // LG030
	ErrUnsupportedCurrency = errors.New("unsupported currency")                 // LG014
	ErrDirection           = errors.New("direction must be DEBIT or CREDIT")    // LG014
)

// EntryInput is one proposed entry. AccountKey is empty for system (clearing) entries.
type EntryInput struct {
	Direction  Direction
	AccountKey string
	Amount     int64
}

// ValidatePosting checks the shape of a proposed posting before anything is written.
// It is pure and deterministic. The database repeats each check, so bypassing this function cannot
// produce an unbalanced or out-of-bounds journal.
func ValidatePosting(entries []EntryInput) error {
	if len(entries) < EntriesMin || len(entries) > EntriesMax {
		return ErrEntryCount
	}
	var debits, credits int64
	seen := make(map[string]struct{}, len(entries))
	for _, e := range entries {
		if e.Amount < AmountMin || e.Amount > AmountMax {
			return ErrAmountOutOfRange
		}
		switch e.Direction {
		case Debit:
			debits += e.Amount
		case Credit:
			credits += e.Amount
		default:
			return ErrDirection
		}
		if e.AccountKey != "" {
			if _, dup := seen[e.AccountKey]; dup {
				return ErrDuplicateAccount
			}
			seen[e.AccountKey] = struct{}{}
		}
	}
	if debits != credits {
		return ErrUnbalanced
	}
	return nil
}

// ApplyDelta returns the balance after one customer entry, or the rule it breaks.
// Inputs are bounded (balance <= BalanceMax, amount <= AmountMax), so the arithmetic cannot overflow int64.
func ApplyDelta(balance int64, d Direction, amount int64) (int64, error) {
	if balance < 0 || balance > BalanceMax {
		return 0, fmt.Errorf("balance %d outside [0, %d]", balance, BalanceMax)
	}
	if amount < AmountMin || amount > AmountMax {
		return 0, ErrAmountOutOfRange
	}
	next := balance
	switch d {
	case Credit:
		next = balance + amount
	case Debit:
		next = balance - amount
	default:
		return 0, ErrDirection
	}
	if next < 0 {
		return 0, ErrInsufficientFunds
	}
	if next > BalanceMax {
		return 0, ErrBalanceLimit
	}
	return next, nil
}

// Currency describes a supported currency.
type Currency struct {
	Code          string
	MinorExponent int
}

// NGN is the only currency in the MVP (architecture 9).
var NGN = Currency{Code: "NGN", MinorExponent: 2}

// LookupCurrency returns the supported currency for a code, or ErrUnsupportedCurrency.
func LookupCurrency(code string) (Currency, error) {
	if code == NGN.Code {
		return NGN, nil
	}
	return Currency{}, ErrUnsupportedCurrency
}
