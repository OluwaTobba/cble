package dbtest

import (
	"context"
	"io/fs"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"core-banking-ledger-engine/db"
)

// schemaFingerprint lists the structure of schema ledger: relations, columns, constraints, triggers,
// functions (by definition hash), and indexes. It does not include row data.
const schemaFingerprintSQL = `
SELECT 'rel ' || c.relname || ' ' || c.relkind::text
  FROM pg_class c WHERE c.relnamespace = 'ledger'::regnamespace
UNION ALL
SELECT 'col ' || table_name || '.' || column_name || ' ' || data_type || ' ' || coalesce(column_default, '')
       || ' ' || is_nullable
  FROM information_schema.columns WHERE table_schema = 'ledger'
UNION ALL
SELECT 'con ' || conrelid::regclass::text || ' ' || conname || ' ' || pg_get_constraintdef(oid)
  FROM pg_constraint WHERE connamespace = 'ledger'::regnamespace
UNION ALL
SELECT 'trg ' || tgname || ' ' || pg_get_triggerdef(oid) || ' enabled=' || tgenabled::text
  FROM pg_trigger WHERE NOT tgisinternal
   AND tgrelid IN (SELECT oid FROM pg_class WHERE relnamespace = 'ledger'::regnamespace)
UNION ALL
SELECT 'fn ' || p.oid::regprocedure::text || ' ' || md5(pg_get_functiondef(p.oid))
  FROM pg_proc p WHERE p.pronamespace = 'ledger'::regnamespace
UNION ALL
SELECT 'idx ' || indexdef FROM pg_indexes WHERE schemaname = 'ledger'
ORDER BY 1`

func fingerprint(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	rows, err := pool.Query(context.Background(), schemaFingerprintSQL)
	if err != nil {
		t.Fatalf("fingerprint: %v", err)
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatalf("scan fingerprint: %v", err)
		}
		lines = append(lines, s)
	}
	return strings.Join(lines, "\n")
}

// TestMigrationRoundTrip rolls every migration down to version 0, applies them again, and requires the same
// schema structure. It drops and rebuilds the ledger schema, so it runs only when DBTEST_ROUNDTRIP=1 is set.
// It is named zz_ so it runs last. Other tests need the schema in place.
func TestMigrationRoundTrip(t *testing.T) {
	if os.Getenv("DBTEST_ROUNDTRIP") != "1" {
		t.Skip("set DBTEST_ROUNDTRIP=1 to run: it drops and rebuilds the ledger schema")
	}
	pool := ownerPool(t)
	ctx := ctxFor(t)

	migrations, err := fs.Sub(db.MigrationsFS, "migrations")
	if err != nil {
		t.Fatalf("migrations fs: %v", err)
	}
	provider, err := goose.NewProvider(goose.DialectPostgres, stdlib.OpenDBFromPool(pool), migrations)
	if err != nil {
		t.Fatalf("goose provider: %v", err)
	}

	before := fingerprint(t, pool)
	if _, err := provider.DownTo(ctx, 0); err != nil {
		t.Fatalf("down to 0: %v", err)
	}
	if _, err := provider.Up(ctx); err != nil {
		t.Fatalf("up again: %v", err)
	}
	after := fingerprint(t, pool)
	if before != after {
		t.Fatalf("schema differs after down-to-zero and up:\n--- before\n%s\n--- after\n%s", before, after)
	}
}
