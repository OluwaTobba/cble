package dbtest

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"core-banking-ledger-engine/internal/store"
)

const postJournalSig = "ledger.post_journal(uuid,text,text,char,text,uuid,text,uuid,text,jsonb)"
const buildReversalSig = "ledger.build_reversal_entries(uuid)"
const submitSig = "ledger.submit_money_request(uuid,text,text,text,char,text,uuid,text,jsonb)"

func queryStrings(t *testing.T, pool *pgxpool.Pool, sql string) []string {
	t.Helper()
	rows, err := pool.Query(ctxFor(t), sql)
	if err != nil {
		t.Fatalf("query %q: %v", sql, err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatalf("scan: %v", err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	return out
}

// TestCatalogOwnership reads pg_catalog directly and requires ledger_owner on every ledger object.
func TestCatalogOwnership(t *testing.T) {
	pool := appPool(t)
	bad := queryStrings(t, pool, `
		SELECT 'relation ' || c.relname || ' owned by ' || pg_get_userbyid(c.relowner)
		  FROM pg_class c WHERE c.relnamespace = 'ledger'::regnamespace
		   AND c.relowner <> (SELECT oid FROM pg_roles WHERE rolname = 'ledger_owner')
		UNION ALL
		SELECT 'function ' || p.proname || ' owned by ' || pg_get_userbyid(p.proowner)
		  FROM pg_proc p WHERE p.pronamespace = 'ledger'::regnamespace
		   AND p.proowner <> (SELECT oid FROM pg_roles WHERE rolname = 'ledger_owner')`)
	if len(bad) != 0 {
		t.Fatalf("objects not owned by ledger_owner: %v", bad)
	}
}

// TestCatalogRolesAndMemberships checks role attributes and memberships exactly (architecture 15.4).
func TestCatalogRolesAndMemberships(t *testing.T) {
	pool := appPool(t)
	roles := queryStrings(t, pool, `
		SELECT rolname || ':' || rolsuper || ':' || rolcreaterole || ':' || rolcreatedb || ':' || rolbypassrls
		       || ':' || rolcanlogin
		  FROM pg_roles WHERE rolname LIKE 'ledger\_%' ORDER BY rolname`)
	want := []string{
		"ledger_app:false:false:false:false:true",
		"ledger_migrator:false:false:false:false:true",
		"ledger_owner:false:false:false:false:false",
		"ledger_readonly:false:false:false:false:true",
	}
	if strings.Join(roles, ",") != strings.Join(want, ",") {
		t.Fatalf("roles = %v, want %v", roles, want)
	}
	m := queryStrings(t, pool, `
		SELECT r.rolname || '>' || m.rolname || ':' || am.inherit_option || ':' || am.set_option
		  FROM pg_auth_members am JOIN pg_roles r ON r.oid = am.roleid JOIN pg_roles m ON m.oid = am.member
		 WHERE r.rolname LIKE 'ledger\_%' OR m.rolname LIKE 'ledger\_%'`)
	if strings.Join(m, ",") != "ledger_owner>ledger_migrator:false:true" {
		t.Fatalf("memberships = %v", m)
	}
}

// TestCatalogFunctionAttributes: posting functions are SECURITY DEFINER, and PUBLIC holds no EXECUTE.
func TestCatalogFunctionAttributes(t *testing.T) {
	pool := appPool(t)
	defs := queryStrings(t, pool, `
		SELECT p.proname || ':' || p.prosecdef
		  FROM pg_proc p WHERE p.pronamespace = 'ledger'::regnamespace AND p.proname IN
		       ('post_journal','build_reversal_entries','submit_money_request','create_account','change_account_status')
		 ORDER BY 1`)
	want := []string{
		"build_reversal_entries:true",
		"change_account_status:true",
		"create_account:true",
		"post_journal:true",
		"submit_money_request:true",
	}
	if strings.Join(defs, ",") != strings.Join(want, ",") {
		t.Fatalf("security definer = %v, want %v", defs, want)
	}
	publicGrants := queryStrings(t, pool, `
		SELECT p.proname FROM pg_proc p, aclexplode(p.proacl) a
		 WHERE p.pronamespace = 'ledger'::regnamespace AND a.grantee = 0`)
	if len(publicGrants) != 0 {
		t.Fatalf("functions executable by PUBLIC: %v", publicGrants)
	}
}

// TestAllFunctionsPinSearchPath covers every ledger function, including the trigger functions.
func TestAllFunctionsPinSearchPath(t *testing.T) {
	pool := appPool(t)
	unpinned := queryStrings(t, pool, `
		SELECT p.proname FROM pg_proc p
		 WHERE p.pronamespace = 'ledger'::regnamespace
		   AND NOT EXISTS (SELECT 1 FROM unnest(coalesce(p.proconfig, '{}')) cfg WHERE cfg LIKE 'search_path=%')`)
	if len(unpinned) != 0 {
		t.Fatalf("functions without a pinned search_path: %v", unpinned)
	}
}

// TestEffectivePrivilegeMatrix runs as ledger_app and checks the grants that matter.
func TestEffectivePrivilegeMatrix(t *testing.T) {
	pool := appPool(t)
	ctx := ctxFor(t)
	var got struct {
		custInsert, entriesInsert, accountsUpdate, submitExec, createExec, changeExec bool
		postExec, buildExec, readonlyRead                                             bool
	}
	err := pool.QueryRow(ctx, `SELECT
		has_table_privilege('ledger.customers', 'INSERT'),
		has_table_privilege('ledger.journal_entries', 'INSERT'),
		has_table_privilege('ledger.accounts', 'UPDATE'),
		has_function_privilege('`+submitSig+`', 'EXECUTE'),
		has_function_privilege('ledger.create_account(uuid,uuid,char)', 'EXECUTE'),
		has_function_privilege('ledger.change_account_status(uuid,uuid,text,text)', 'EXECUTE'),
		has_function_privilege('`+postJournalSig+`', 'EXECUTE'),
		has_function_privilege('`+buildReversalSig+`', 'EXECUTE'),
		has_table_privilege('ledger.accounts', 'SELECT')`).Scan(
		&got.custInsert, &got.entriesInsert, &got.accountsUpdate, &got.submitExec,
		&got.createExec, &got.changeExec, &got.postExec, &got.buildExec, &got.readonlyRead)
	if err != nil {
		t.Fatalf("privilege matrix: %v", err)
	}
	if !got.custInsert || !got.submitExec || !got.createExec || !got.changeExec || !got.readonlyRead {
		t.Fatalf("app is missing a required grant: %+v", got)
	}
	if got.entriesInsert || got.accountsUpdate || got.postExec || got.buildExec {
		t.Fatalf("app holds a forbidden privilege: %+v", got)
	}
}

// TestAppRoleCannotEscalate: every statement must fail with 42501, using the app's own session.
func TestAppRoleCannotEscalate(t *testing.T) {
	pool := appPool(t)
	statements := []string{
		"SET ROLE ledger_owner",
		"SET ROLE ledger_migrator",
		"SET SESSION AUTHORIZATION postgres",
		"CREATE ROLE probe_role_escalation",
		"CREATE TABLE ledger.probe (id int)",
		"CREATE TABLE public.probe (id int)",
		"ALTER TABLE ledger.accounts OWNER TO ledger_app",
		"DROP TABLE ledger.accounts",
	}
	for _, sql := range statements {
		_, err := pool.Exec(ctxFor(t), sql)
		if got := pgCode(err); got != "42501" {
			t.Fatalf("%q: SQLSTATE %q (err=%v), want 42501", sql, got, err)
		}
	}
}

// migratorConn opens a session as ledger_migrator, without SET ROLE.
func migratorConn(t *testing.T) *pgx.Conn {
	t.Helper()
	conn, err := pgx.Connect(ctxFor(t), requireEnv(t, "TEST_MIGRATOR_DATABASE_URL"))
	if err != nil {
		t.Fatalf("migrator connect: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	return conn
}

func TestMigratorWithoutSetRoleCannotDDL(t *testing.T) {
	conn := migratorConn(t)
	_, err := conn.Exec(ctxFor(t), "CREATE TABLE ledger.probe_no_role (id int)")
	wantCode(t, err, "42501")
}

func TestMigratorWithSetRoleOwnsResult(t *testing.T) {
	conn := migratorConn(t)
	ctx := ctxFor(t)
	if _, err := conn.Exec(ctx, "SET ROLE ledger_owner; CREATE TABLE ledger.probe_with_role (id int)"); err != nil {
		t.Fatalf("create with SET ROLE: %v", err)
	}
	var owner string
	if err := conn.QueryRow(ctx, `SELECT pg_get_userbyid(relowner) FROM pg_class
		WHERE relname = 'probe_with_role' AND relnamespace = 'ledger'::regnamespace`).Scan(&owner); err != nil {
		t.Fatalf("owner lookup: %v", err)
	}
	if owner != "ledger_owner" {
		t.Fatalf("owner = %q, want ledger_owner", owner)
	}
	if _, err := conn.Exec(ctx, "SET ROLE ledger_owner; DROP TABLE ledger.probe_with_role"); err != nil {
		t.Fatalf("cleanup: %v", err)
	}
}

// TestMigrationOwnershipAudit creates an object owned by the migrator, which requires superuser to assign,
// and requires the audit to report it. The superuser cleans up.
func TestMigrationOwnershipAudit(t *testing.T) {
	super := superConn(t)
	ctx := ctxFor(t)
	if _, err := super.Exec(ctx, "CREATE TABLE ledger.audit_probe (id int)"); err != nil {
		t.Fatalf("create probe: %v", err)
	}
	t.Cleanup(func() { _, _ = super.Exec(context.Background(), "DROP TABLE IF EXISTS ledger.audit_probe") })
	if _, err := super.Exec(ctx, "ALTER TABLE ledger.audit_probe OWNER TO ledger_migrator"); err != nil {
		t.Fatalf("assign owner: %v", err)
	}
	ownerPoolForAudit := appPool(t)
	err := store.AuditOwnership(ctx, ownerPoolForAudit)
	if err == nil || !strings.Contains(err.Error(), "audit_probe") {
		t.Fatalf("audit error = %v, want a report naming audit_probe", err)
	}
}

func TestAppRoleCannotWriteIdempotencyDirectly(t *testing.T) {
	pool := appPool(t)
	_, err := pool.Exec(ctxFor(t), `INSERT INTO ledger.idempotency_keys (customer_id, idempotency_key, operation,
		request_fingerprint, outcome, error_code) VALUES (gen_random_uuid(), 'k', 'DEPOSIT', repeat('a', 64), 'REJECTED', 'LG012')`)
	wantCode(t, err, "42501")
}

func TestAppCannotCallPostJournal(t *testing.T) {
	pool := appPool(t)
	_, err := pool.Exec(ctxFor(t), `SELECT ledger.post_journal(gen_random_uuid(), 'x', 'DEPOSIT', 'NGN', NULL,
		NULL, NULL, NULL, NULL, '[]'::jsonb)`)
	wantCode(t, err, "42501")
}

func TestAppCannotCallBuildReversalEntries(t *testing.T) {
	pool := appPool(t)
	_, err := pool.Exec(ctxFor(t), `SELECT ledger.build_reversal_entries(gen_random_uuid())`)
	wantCode(t, err, "42501")
}
