package ledger

// Status is an account lifecycle state (architecture 10).
type Status string

const (
	StatusActive Status = "ACTIVE"
	StatusFrozen Status = "FROZEN"
	StatusClosed Status = "CLOSED"
)

// transitions is the single table of allowed changes. change_account_status in the database implements the
// same table. A parity test runs both against the same cases (Phase 4, TestStatusTransitionParity).
var transitions = map[Status]map[Status]bool{
	StatusActive: {StatusFrozen: true, StatusClosed: true},
	StatusFrozen: {StatusActive: true, StatusClosed: true},
	// StatusClosed is terminal: no entries map to it.
}

// CanTransition reports whether from -> to is an allowed change. A same-state request is not a transition.
func CanTransition(from, to Status) bool {
	return transitions[from][to]
}

// AllowsPostings reports whether an account in this state may take part in any entry (architecture 10).
func (s Status) AllowsPostings() bool {
	return s == StatusActive
}

// ClosingRequiresZeroBalance reports whether moving to this state needs a zero balance.
func ClosingRequiresZeroBalance(to Status) bool {
	return to == StatusClosed
}
