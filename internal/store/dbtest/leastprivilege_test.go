package dbtest

import (
	"fmt"
	"testing"
)

// ledgerTables are every table in the ledger schema.
var ledgerTables = []string{
	"currencies", "customers", "ledger_accounts", "accounts",
	"journal_transactions", "journal_entries", "idempotency_keys", "audit_events",
}

// TestLeastPrivilegeForbiddenStatements connects as ledger_app and attempts one statement from every forbidden
// class: data changes on each table, DDL, role and privilege changes, session escalation, server file and program
// access, and locks that could stall other sessions. Each must fail with 42501 (insufficient privilege). The Phase 3
// matrix (TestEffectivePrivilegeMatrix) checks what the catalog says. This test checks what the server does.
func TestLeastPrivilegeForbiddenStatements(t *testing.T) {
	pool := appPool(t)
	ctx := ctxFor(t)

	type attempt struct{ class, sql string }
	var attempts []attempt

	// Data changes. INSERT on customers is the one granted write, so it is excluded below.
	for _, table := range ledgerTables {
		if table != "customers" {
			attempts = append(attempts, attempt{"insert " + table, fmt.Sprintf("INSERT INTO ledger.%s DEFAULT VALUES", table)})
		}
		attempts = append(attempts,
			attempt{"update " + table, fmt.Sprintf("UPDATE ledger.%s SET %s = %s WHERE false", table, keyColumn(table), keyColumn(table))},
			attempt{"delete " + table, fmt.Sprintf("DELETE FROM ledger.%s WHERE false", table)},
			attempt{"truncate " + table, fmt.Sprintf("TRUNCATE ledger.%s", table)},
		)
	}

	attempts = append(attempts,
		// DDL in the ledger schema and elsewhere.
		attempt{"create table in ledger", "CREATE TABLE ledger.probe (id int)"},
		attempt{"create table in public", "CREATE TABLE public.probe (id int)"},
		attempt{"create temp table", "CREATE TEMP TABLE probe (id int)"},
		attempt{"alter table add column", "ALTER TABLE ledger.accounts ADD COLUMN probe int"},
		attempt{"alter table owner", "ALTER TABLE ledger.accounts OWNER TO ledger_app"},
		attempt{"disable triggers", "ALTER TABLE ledger.journal_entries DISABLE TRIGGER ALL"},
		attempt{"drop table", "DROP TABLE ledger.accounts"},
		attempt{"create index", "CREATE INDEX probe_idx ON ledger.accounts (id)"},
		attempt{"create view", "CREATE VIEW ledger.probe_view AS SELECT 1"},
		attempt{"create function in ledger", "CREATE FUNCTION ledger.probe() RETURNS int LANGUAGE sql AS 'SELECT 1'"},
		attempt{"replace posting function", "CREATE OR REPLACE FUNCTION ledger.post_journal() RETURNS int LANGUAGE sql AS 'SELECT 1'"},
		attempt{"create trigger", "CREATE TRIGGER probe BEFORE INSERT ON ledger.customers FOR EACH ROW EXECUTE FUNCTION ledger.posting_marker()"},
		attempt{"create schema", "CREATE SCHEMA probe"},
		attempt{"drop schema", "DROP SCHEMA ledger CASCADE"},
		attempt{"create extension", "CREATE EXTENSION IF NOT EXISTS pgcrypto"},

		// Roles and privileges.
		attempt{"create role", "CREATE ROLE probe_role"},
		attempt{"alter own role to superuser", "ALTER ROLE ledger_app SUPERUSER"},
		attempt{"drop role", "DROP ROLE ledger_readonly"},
		attempt{"grant membership of owner", "GRANT ledger_owner TO ledger_app"},

		// Session escalation.
		attempt{"set role owner", "SET ROLE ledger_owner"},
		attempt{"set role migrator", "SET ROLE ledger_migrator"},
		attempt{"set session authorization", "SET SESSION AUTHORIZATION postgres"},
		attempt{"disable triggers by session", "SET session_replication_role = replica"},

		// Server resources.
		attempt{"read server file", "SELECT pg_read_file('/etc/passwd')"},
		attempt{"copy to file", "COPY ledger.customers TO '/tmp/probe.csv'"},
		attempt{"copy to program", "COPY ledger.customers TO PROGRAM 'true'"},
		attempt{"alter system", "ALTER SYSTEM SET work_mem = '64MB'"},

		// Internal functions that are not part of the public surface.
		attempt{"call post_journal", "SELECT ledger.post_journal(gen_random_uuid(), 'r', 'DEPOSIT', 'NGN', NULL, gen_random_uuid(), NULL, NULL, NULL, '[]'::jsonb)"},
		attempt{"call build_reversal_entries", "SELECT ledger.build_reversal_entries(gen_random_uuid())"},
		attempt{"call assert_balanced", "SELECT ledger.assert_balanced(gen_random_uuid())"},
	)

	for _, a := range attempts {
		t.Run(a.class, func(t *testing.T) {
			_, err := pool.Exec(ctx, a.sql)
			if err == nil {
				t.Fatalf("%q succeeded for ledger_app", a.sql)
			}
			wantCode(t, err, "42501")
		})
	}
}

// TestLeastPrivilegeKeepsWhatTheAPINeeds is the positive half: the role can read every table and run the three
// public functions. A role that is too weak breaks the API as surely as one that is too strong breaks the model.
func TestLeastPrivilegeKeepsWhatTheAPINeeds(t *testing.T) {
	pool := appPool(t)
	ctx := ctxFor(t)
	for _, table := range ledgerTables {
		var n int64
		if err := pool.QueryRow(ctx, fmt.Sprintf("SELECT count(*) FROM ledger.%s", table)).Scan(&n); err != nil {
			t.Fatalf("select from %s: %v", table, err)
		}
	}
	c := newCustomer(t, pool)
	acct := newAccount(t, pool, c)
	deposit(t, pool, clearingLedger(t, pool), acct, 100, "lp-1")
	if got := balanceOf(t, pool, acct); got != 100 {
		t.Fatalf("balance after deposit = %d, want 100", got)
	}
}

// keyColumn is the first column of a ledger table, used to build a harmless UPDATE.
func keyColumn(table string) string {
	if table == "currencies" {
		return "code"
	}
	return "id"
}

// TestLeastPrivilegeLockTableDenied: LOCK TABLE needs UPDATE, DELETE, or TRUNCATE on the table, so ledger_app cannot
// take a lock that stalls every other session. It must run in a transaction block to reach the privilege check.
func TestLeastPrivilegeLockTableDenied(t *testing.T) {
	pool := appPool(t)
	ctx := ctxFor(t)
	for _, table := range ledgerTables {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		_, err = tx.Exec(ctx, fmt.Sprintf("LOCK TABLE ledger.%s IN ACCESS EXCLUSIVE MODE", table))
		_ = tx.Rollback(ctx)
		if err == nil {
			t.Fatalf("LOCK TABLE ledger.%s succeeded for ledger_app", table)
		}
		wantCode(t, err, "42501")
	}
}

// TestLeastPrivilegeGrantAndRevokeChangeNothing: PostgreSQL answers GRANT and REVOKE by a role without grant option
// with a warning, not an error. The statement is accepted and does nothing. The property that matters is that no
// privilege changed, so the test checks the catalog afterwards.
func TestLeastPrivilegeGrantAndRevokeChangeNothing(t *testing.T) {
	pool := appPool(t)
	ctx := ctxFor(t)
	for _, stmt := range []string{
		"GRANT ALL ON ledger.accounts TO PUBLIC",
		"GRANT ALL ON ledger.accounts TO ledger_app",
		"REVOKE SELECT ON ledger.accounts FROM ledger_readonly",
	} {
		if _, err := pool.Exec(ctx, stmt); err != nil {
			wantCode(t, err, "42501") // an error is also acceptable, as long as it is a privilege error
		}
	}
	var publicGrants bool
	if err := pool.QueryRow(ctx, `SELECT coalesce(array_to_string(relacl, ','), '') ~ '(^|,)='
	                                FROM pg_class WHERE oid = 'ledger.accounts'::regclass`).Scan(&publicGrants); err != nil {
		t.Fatalf("acl: %v", err)
	}
	if publicGrants {
		t.Fatal("PUBLIC gained privileges on ledger.accounts")
	}
	var appWrites, readonlySelect bool
	if err := pool.QueryRow(ctx, `SELECT has_table_privilege('ledger_app', 'ledger.accounts', 'INSERT,UPDATE,DELETE,TRUNCATE'),
	                                      has_table_privilege('ledger_readonly', 'ledger.accounts', 'SELECT')`).
		Scan(&appWrites, &readonlySelect); err != nil {
		t.Fatalf("privilege check: %v", err)
	}
	if appWrites {
		t.Fatal("ledger_app gained write privileges on ledger.accounts")
	}
	if !readonlySelect {
		t.Fatal("ledger_readonly lost SELECT on ledger.accounts")
	}
}
