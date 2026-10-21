// Package store owns the PostgreSQL connection pool, session settings, and the runtime privilege checks.
package store

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// SessionOptions are applied to every new connection, not once per pool.
type SessionOptions struct {
	// Role, when non-empty, is assumed with SET ROLE on every connection (used by cmd/migrate).
	Role string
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
	stmts := []string{
		"SET search_path = ledger, pg_catalog",
		"SET lock_timeout = '3s'",
		"SET statement_timeout = '5s'",
		"SET idle_in_transaction_session_timeout = '10s'",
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
