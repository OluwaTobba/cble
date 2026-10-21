package store

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
)

// ownershipQuery returns every ledger-schema object whose owner is not ledger_owner, plus the schema itself.
// It reads pg_catalog directly, so it checks what PostgreSQL recorded, not what a migration intended.
const ownershipQuery = `
WITH owner AS (SELECT oid FROM pg_roles WHERE rolname = 'ledger_owner')
SELECT 'schema' AS kind, n.nspname::text AS name, pg_get_userbyid(n.nspowner)::text AS owner
  FROM pg_namespace n
 WHERE n.nspname = 'ledger' AND n.nspowner <> (SELECT oid FROM owner)
UNION ALL
SELECT 'relation', c.relname::text, pg_get_userbyid(c.relowner)::text
  FROM pg_class c
 WHERE c.relnamespace = to_regnamespace('ledger')
   AND c.relowner <> (SELECT oid FROM owner)
UNION ALL
SELECT 'function', p.proname::text, pg_get_userbyid(p.proowner)::text
  FROM pg_proc p
 WHERE p.pronamespace = to_regnamespace('ledger')
   AND p.proowner <> (SELECT oid FROM owner)
UNION ALL
SELECT 'schema-present', 'ledger', ''
 WHERE to_regnamespace('ledger') IS NULL`

// AuditOwnership returns an error listing every object in schema ledger that is not owned by ledger_owner.
// A missing schema is also an error.
func AuditOwnership(ctx context.Context, pool *pgxpool.Pool) error {
	rows, err := pool.Query(ctx, ownershipQuery)
	if err != nil {
		return fmt.Errorf("ownership audit query: %w", err)
	}
	defer rows.Close()

	var bad []string
	for rows.Next() {
		var kind, name, owner string
		if err := rows.Scan(&kind, &name, &owner); err != nil {
			return fmt.Errorf("ownership audit scan: %w", err)
		}
		if kind == "schema-present" {
			bad = append(bad, "schema ledger does not exist")
			continue
		}
		bad = append(bad, fmt.Sprintf("%s %s owned by %q", kind, name, owner))
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("ownership audit rows: %w", err)
	}
	if len(bad) > 0 {
		return errors.New("ownership audit failed: " + strings.Join(bad, "; "))
	}
	return nil
}
