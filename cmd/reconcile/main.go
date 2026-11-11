// Command reconcile runs read-only consistency checks against the ledger. It connects as ledger_readonly and writes
// nothing. Output is one JSON line per discrepancy on stdout.
//
// Exit codes: 0 clean, 2 discrepancies found, 1 execution error (architecture 6.5).
package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"time"

	"github.com/jackc/pgx/v5"

	"core-banking-ledger-engine/internal/config"
	"core-banking-ledger-engine/internal/reconcile"
	"core-banking-ledger-engine/internal/store"
)

const (
	exitClean         = 0
	exitError         = 1
	exitDiscrepancies = 2
)

func main() {
	os.Exit(run(os.LookupEnv, os.Args[1:], os.Stdout, os.Stderr))
}

// run is main without the process exit, so tests can drive it.
func run(lookup config.Lookup, args []string, stdout, stderr io.Writer) int {
	if len(args) != 0 {
		fmt.Fprintln(stderr, "reconcile takes no arguments")
		return exitError
	}
	cfg, err := config.LoadReconcile(lookup)
	if err != nil {
		fmt.Fprintln(stderr, "configuration error:", err)
		return exitError
	}
	logger := slog.New(slog.NewJSONHandler(stderr, &slog.HandlerOptions{Level: parseLevel(cfg.LogLevel)}))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	pool, err := store.NewPool(ctx, cfg.ReadonlyURL, 2, store.ReportingSession())
	if err != nil {
		logger.Error("connect failed")
		return exitError
	}
	defer pool.Close()

	// One read-only, repeatable-read transaction: every check sees the same snapshot.
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		logger.Error("begin failed")
		return exitError
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	found, err := reconcile.Run(ctx, tx, stdout)
	if err != nil {
		logger.Error("reconciliation failed", "error", err.Error())
		return exitError
	}
	return exitCode(found)
}

// exitCode maps a discrepancy count to the documented exit code.
func exitCode(found int) int {
	if found > 0 {
		return exitDiscrepancies
	}
	return exitClean
}

func parseLevel(s string) slog.Level {
	switch s {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}
