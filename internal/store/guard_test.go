package store

import (
	"strings"
	"testing"
)

func TestViolations(t *testing.T) {
	clean := RuntimeIdentity{CurrentUser: "ledger_app"}
	cases := []struct {
		name   string
		id     RuntimeIdentity
		expect string
		want   string // substring; empty means no violations
	}{
		{"clean app role", clean, "ledger_app", ""},
		{"wrong role", RuntimeIdentity{CurrentUser: "ledger_migrator"}, "ledger_app", "expected \"ledger_app\""},
		{"superuser", RuntimeIdentity{CurrentUser: "ledger_app", Superuser: true}, "ledger_app", "superuser"},
		{"CREATEROLE", RuntimeIdentity{CurrentUser: "ledger_app", CreateRole: true}, "ledger_app", "CREATEROLE"},
		{"CREATEDB", RuntimeIdentity{CurrentUser: "ledger_app", CreateDB: true}, "ledger_app", "CREATEDB"},
		{"BYPASSRLS", RuntimeIdentity{CurrentUser: "ledger_app", BypassRLS: true}, "ledger_app", "BYPASSRLS"},
		{"member of owner", RuntimeIdentity{CurrentUser: "ledger_app", MemberOfOwner: true}, "ledger_app", "ledger_owner"},
		{"member of migrator", RuntimeIdentity{CurrentUser: "ledger_app", MemberOfMigrator: true}, "ledger_app", "ledger_migrator"},
		{"owns object", RuntimeIdentity{CurrentUser: "ledger_app", OwnsLedgerObject: true}, "ledger_app", "owns an object"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := tc.id.Violations(tc.expect)
			if tc.want == "" {
				if len(v) != 0 {
					t.Fatalf("unexpected violations: %v", v)
				}
				return
			}
			if !containsSub(v, tc.want) {
				t.Fatalf("violations %v do not include %q", v, tc.want)
			}
		})
	}
}

func containsSub(list []string, sub string) bool {
	for _, s := range list {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}
