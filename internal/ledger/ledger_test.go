package ledger

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
)

func TestValidatePosting(t *testing.T) {
	ok := []EntryInput{{Debit, "a", 500}, {Credit, "b", 500}}
	cases := []struct {
		name    string
		entries []EntryInput
		want    error
	}{
		{"balanced transfer", ok, nil},
		{"deposit with clearing", []EntryInput{{Debit, "", 500}, {Credit, "b", 500}}, nil},
		{"single entry", []EntryInput{{Credit, "a", 5}}, ErrEntryCount},
		{"eleven entries", make11(), ErrEntryCount},
		{"zero amount", []EntryInput{{Debit, "a", 0}, {Credit, "b", 0}}, ErrAmountOutOfRange},
		{"negative amount", []EntryInput{{Debit, "a", -1}, {Credit, "b", -1}}, ErrAmountOutOfRange},
		{"amount above max", []EntryInput{{Debit, "a", AmountMax + 1}, {Credit, "b", AmountMax + 1}}, ErrAmountOutOfRange},
		{"unbalanced", []EntryInput{{Debit, "a", 500}, {Credit, "b", 499}}, ErrUnbalanced},
		{"duplicate account", []EntryInput{{Debit, "a", 500}, {Credit, "a", 500}}, ErrDuplicateAccount},
		{"bad direction", []EntryInput{{"SIDEWAYS", "a", 500}, {Credit, "b", 500}}, ErrDirection},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ValidatePosting(tc.entries); got != tc.want {
				t.Fatalf("ValidatePosting = %v, want %v", got, tc.want)
			}
		})
	}
}

func make11() []EntryInput {
	out := make([]EntryInput, 0, 11)
	for i := 0; i < 11; i++ {
		out = append(out, EntryInput{Debit, "", 1})
	}
	return out
}

func TestApplyDelta(t *testing.T) {
	cases := []struct {
		name    string
		balance int64
		dir     Direction
		amount  int64
		want    int64
		wantErr error
	}{
		{"credit into zero", 0, Credit, 500, 500, nil},
		{"debit exact balance", 500, Debit, 500, 0, nil},
		{"debit overdraws", 499, Debit, 500, 0, ErrInsufficientFunds},
		{"credit to exact max", BalanceMax - 5, Credit, 5, BalanceMax, nil},
		{"credit over max", BalanceMax - 5, Credit, 6, 0, ErrBalanceLimit},
		{"max amount into max-minus", BalanceMax - AmountMax, Credit, AmountMax, BalanceMax, nil},
		{"amount above bound", 0, Credit, AmountMax + 1, 0, ErrAmountOutOfRange},
		{"stored balance corrupt", BalanceMax + 1, Credit, 1, 0, nil}, // rejected below, see wantCorrupt
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "stored balance corrupt" {
				if _, err := ApplyDelta(tc.balance, tc.dir, tc.amount); err == nil {
					t.Fatal("balance above max must be refused")
				}
				return
			}
			got, err := ApplyDelta(tc.balance, tc.dir, tc.amount)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("error = %v, want %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Fatalf("balance = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestStatusTransitions(t *testing.T) {
	cases := []struct {
		from, to Status
		want     bool
	}{
		{StatusActive, StatusFrozen, true},
		{StatusActive, StatusClosed, true},
		{StatusFrozen, StatusActive, true},
		{StatusFrozen, StatusClosed, true},
		{StatusActive, StatusActive, false}, // same state is not a transition
		{StatusFrozen, StatusFrozen, false},
		{StatusClosed, StatusActive, false}, // terminal
		{StatusClosed, StatusFrozen, false},
		{StatusClosed, StatusClosed, false},
	}
	for _, tc := range cases {
		if got := CanTransition(tc.from, tc.to); got != tc.want {
			t.Fatalf("CanTransition(%s,%s) = %v, want %v", tc.from, tc.to, got, tc.want)
		}
	}
	if !StatusActive.AllowsPostings() || StatusFrozen.AllowsPostings() || StatusClosed.AllowsPostings() {
		t.Fatal("only ACTIVE accounts allow postings")
	}
	if !ClosingRequiresZeroBalance(StatusClosed) || ClosingRequiresZeroBalance(StatusFrozen) {
		t.Fatal("only CLOSED requires a zero balance")
	}
}

func TestLookupCurrency(t *testing.T) {
	if c, err := LookupCurrency("NGN"); err != nil || c.MinorExponent != 2 {
		t.Fatalf("NGN lookup = %+v, %v", c, err)
	}
	for _, bad := range []string{"USD", "ngn", "", "NGNX"} {
		if _, err := LookupCurrency(bad); !errors.Is(err, ErrUnsupportedCurrency) {
			t.Fatalf("LookupCurrency(%q) error = %v", bad, err)
		}
	}
}

// TestStoredRejectionsMatchFunction keeps the Go table and the SQL function in agreement. The function
// lists the SQLSTATEs it stores as REJECTED. If one side changes without the other, this test fails.
func TestStoredRejectionsMatchFunction(t *testing.T) {
	src := latestSubmitDefinition(t)
	re := regexp.MustCompile(`SQLSTATE '(LG\d{3})'`)
	var fromSQL []string
	for _, m := range re.FindAllStringSubmatch(src, -1) {
		fromSQL = append(fromSQL, m[1])
	}
	fromGo := StoredRejections()
	sort.Strings(fromSQL)
	sort.Strings(fromGo)
	if len(fromSQL) == 0 || !equal(fromSQL, fromGo) {
		t.Fatalf("stored rejections differ: SQL=%v Go=%v", fromSQL, fromGo)
	}
}

// latestSubmitDefinition returns the Up half of the newest migration that defines submit_money_request. A later
// migration may replace the function (0010 did), so reading a fixed file would check a stale copy.
func latestSubmitDefinition(t *testing.T) string {
	t.Helper()
	files, err := filepath.Glob("../../db/migrations/*.sql")
	if err != nil || len(files) == 0 {
		t.Fatalf("list migrations: %v", err)
	}
	sort.Strings(files)
	for i := len(files) - 1; i >= 0; i-- {
		raw, err := os.ReadFile(files[i])
		if err != nil {
			t.Fatalf("read %s: %v", files[i], err)
		}
		up := string(raw)
		if cut := strings.Index(up, "-- +goose Down"); cut >= 0 {
			up = up[:cut]
		}
		if strings.Contains(up, "FUNCTION ledger.submit_money_request(") {
			return up
		}
	}
	t.Fatal("no migration defines submit_money_request")
	return ""
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestConcurrentReadsAreRaceFree exercises the shared rule tables from many goroutines. Run with -race.
func TestConcurrentReadsAreRaceFree(t *testing.T) {
	var wg sync.WaitGroup
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if _, ok := ClassifyStored("LG012"); !ok {
				t.Errorf("LG012 must be stored")
			}
			if _, ok := ClassifyValidation("LG032"); !ok {
				t.Errorf("LG032 must classify")
			}
			if !CanTransition(StatusActive, StatusFrozen) {
				t.Errorf("transition table read failed")
			}
			if err := ValidatePosting([]EntryInput{{Debit, "a", int64(i + 1)}, {Credit, "b", int64(i + 1)}}); err != nil {
				t.Errorf("valid posting rejected: %v", err)
			}
		}(i)
	}
	wg.Wait()
}
