// Command migrate applies, rolls back, and reports database migrations.
//
// It connects as ledger_migrator, assumes ledger_owner on every connection with SET ROLE,
// runs goose migrations, and then audits catalog ownership. Any mismatch exits with status 1.
package main

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"time"

	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"core-banking-ledger-engine/db"
	"core-banking-ledger-engine/internal/config"
	"core-banking-ledger-engine/internal/store"
)

func main() {
	if err := run(context.Background(), os.Args[1:], os.LookupEnv, os.Stdout); err != nil {
		// Errors are printed without DSNs. The store and config packages never echo a DSN.
		fmt.Fprintln(os.Stderr, "migrate:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, lookup config.Lookup, out *os.File) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: migrate up|down|status")
	}
	cmd := args[0]
	if cmd != "up" && cmd != "down" && cmd != "status" {
		return fmt.Errorf("unknown command %q (want up, down, or status)", cmd)
	}

	cfg, err := config.LoadMigrate(lookup)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	// One pool, one connection: goose's session lock and version table need a stable session.
	pool, err := store.NewPool(ctx, cfg.MigrateURL, 1, store.SessionOptions{Role: "ledger_owner"})
	if err != nil {
		return err
	}
	defer pool.Close()

	migrations, err := fs.Sub(db.MigrationsFS, "migrations")
	if err != nil {
		return fmt.Errorf("migrations filesystem: %w", err)
	}
	provider, err := goose.NewProvider(goose.DialectPostgres, stdlib.OpenDBFromPool(pool), migrations)
	if err != nil {
		return fmt.Errorf("goose provider: %w", err)
	}

	switch cmd {
	case "up":
		results, err := provider.Up(ctx)
		if err != nil {
			return fmt.Errorf("migrate up: %w", err)
		}
		fmt.Fprintf(out, "applied %d migration(s)\n", len(results))
	case "down":
		result, err := provider.Down(ctx)
		if err != nil {
			return fmt.Errorf("migrate down: %w", err)
		}
		fmt.Fprintf(out, "rolled back %s\n", result.Source.Path)
	case "status":
		statuses, err := provider.Status(ctx)
		if err != nil {
			return fmt.Errorf("migrate status: %w", err)
		}
		for _, s := range statuses {
			state := "pending"
			if s.State == goose.StateApplied {
				state = "applied"
			}
			fmt.Fprintf(out, "%s %s\n", state, s.Source.Path)
		}
	}

	// Ownership is checked after every command that can change objects, and after status for good measure.
	if err := store.AuditOwnership(ctx, pool); err != nil {
		return err
	}
	fmt.Fprintln(out, "ownership audit passed")
	return nil
}
