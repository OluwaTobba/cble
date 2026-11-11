// Package store owns the PostgreSQL connection pool, session settings, and the runtime privilege checks.
package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// SessionOptions are applied to every new connection, not once per pool.
type SessionOptions struct {
	// Role, when non-empty, is assumed with SET ROLE on every connection (used by cmd/migrate).
	Role string
	// StatementTimeout and IdleInTransactionTimeout override the defaults (5s and 10s) for long read-only work. Zero
	// keeps the default. The API keeps the defaults: a request should never run that long.
	StatementTimeout         time.Duration
	IdleInTransactionTimeout time.Duration
}

// ReportingSession is for cmd/reconcile and tests that run it. Reconciliation scans whole tables in one read-only
// transaction, which grows with the ledger, so the API's 5 second statement timeout does not fit. The command's own
// context bounds the whole run.
func ReportingSession() SessionOptions {
	return SessionOptions{StatementTimeout: 4 * time.Minute, IdleInTransactionTimeout: 4 * time.Minute}
}

// NewPool creates a pool whose connections all receive the same session settings.
func NewPool(ctx context.Context, dsn string, maxConns int32, opts SessionOptions) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		// Do not wrap the parse error: it can echo the DSN.
		return nil, fmt.Errorf("parse database URL: invalid format")
	}
	cfg.MaxConns = maxConns
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		return applySession(ctx, conn, opts)
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("create pool: %w", err)
	}
	return pool, nil
}

func applySession(ctx context.Context, conn *pgx.Conn, opts SessionOptions) error {
	statement, idle := 5*time.Second, 10*time.Second
	if opts.StatementTimeout > 0 {
		statement = opts.StatementTimeout
	}
	if opts.IdleInTransactionTimeout > 0 {
		idle = opts.IdleInTransactionTimeout
	}
	stmts := []string{
		"SET search_path = ledger, pg_catalog",
		"SET lock_timeout = '3s'",
		fmt.Sprintf("SET statement_timeout = '%dms'", statement.Milliseconds()),
		fmt.Sprintf("SET idle_in_transaction_session_timeout = '%dms'", idle.Milliseconds()),
	}
	if opts.Role != "" {
		stmts = append(stmts, "SET ROLE "+pgx.Identifier{opts.Role}.Sanitize())
	}
	for _, s := range stmts {
		if _, err := conn.Exec(ctx, s); err != nil {
			return fmt.Errorf("session setup %q failed", s)
		}
	}
	return nil
}
