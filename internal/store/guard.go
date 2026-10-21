package store

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
)

// RuntimeIdentity is what the database reports about the role the process is connected as.
type RuntimeIdentity struct {
	CurrentUser      string
	Superuser        bool
	CreateRole       bool
	CreateDB         bool
	BypassRLS        bool
	MemberOfOwner    bool
	MemberOfMigrator bool
	OwnsLedgerObject bool
}

// Violations lists every reason the identity must not serve traffic. An empty result means it may.
// It is a pure function so each rule is unit-testable without a database.
func (r RuntimeIdentity) Violations(expectedRole string) []string {
	var v []string
	if r.CurrentUser != expectedRole {
		v = append(v, fmt.Sprintf("connected as %q, expected %q", r.CurrentUser, expectedRole))
	}
	if r.Superuser {
		v = append(v, "role is a superuser")
	}
	if r.CreateRole {
		v = append(v, "role has CREATEROLE")
	}
	if r.CreateDB {
		v = append(v, "role has CREATEDB")
	}
	if r.BypassRLS {
		v = append(v, "role has BYPASSRLS")
	}
	if r.MemberOfOwner {
		v = append(v, "role is a member of ledger_owner")
	}
	if r.MemberOfMigrator {
		v = append(v, "role is a member of ledger_migrator")
	}
	if r.OwnsLedgerObject {
		v = append(v, "role owns an object in schema ledger or public")
	}
	return v
}

const runtimeIdentityQuery = `
SELECT current_user::text,
       r.rolsuper,
       r.rolcreaterole,
       r.rolcreatedb,
       r.rolbypassrls,
       pg_has_role(current_user, 'ledger_owner', 'MEMBER'),
       pg_has_role(current_user, 'ledger_migrator', 'MEMBER'),
       EXISTS (SELECT 1 FROM pg_class c
                WHERE c.relowner = r.oid
                  AND c.relnamespace IN (to_regnamespace('ledger'), to_regnamespace('public')))
    OR EXISTS (SELECT 1 FROM pg_proc p
                WHERE p.proowner = r.oid
                  AND p.pronamespace IN (to_regnamespace('ledger'), to_regnamespace('public')))
FROM pg_roles r
WHERE r.rolname = current_user`

// ReadRuntimeIdentity queries the catalog for the current connection's identity.
func ReadRuntimeIdentity(ctx context.Context, pool *pgxpool.Pool) (RuntimeIdentity, error) {
	var id RuntimeIdentity
	err := pool.QueryRow(ctx, runtimeIdentityQuery).Scan(
		&id.CurrentUser,
		&id.Superuser,
		&id.CreateRole,
		&id.CreateDB,
		&id.BypassRLS,
		&id.MemberOfOwner,
		&id.MemberOfMigrator,
		&id.OwnsLedgerObject,
	)
	if err != nil {
		return RuntimeIdentity{}, fmt.Errorf("read runtime identity: %w", err)
	}
	return id, nil
}
