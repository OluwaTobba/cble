// Command api runs the HTTP service.
//
// Startup order: validate configuration, connect as the application role, verify that role is not
// privileged (architecture section 15.5), then listen. Shutdown drains in-flight requests for up to 15 seconds.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"core-banking-ledger-engine/internal/config"
	httpapi "core-banking-ledger-engine/internal/http"
	"core-banking-ledger-engine/internal/observability"
	"core-banking-ledger-engine/internal/service"
	"core-banking-ledger-engine/internal/store"
)

// expectedRole is the only role the API may run as.
const expectedRole = "ledger_app"

const shutdownTimeout = 15 * time.Second

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "api:", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load(os.LookupEnv)
	if err != nil {
		return err
	}
	logger := observability.NewLogger(os.Stdout, cfg.Env, cfg.LogLevel)
	slog.SetDefault(logger)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := store.NewPool(ctx, cfg.DatabaseURL, cfg.DBMaxConns, store.SessionOptions{})
	if err != nil {
		return err
	}
	defer pool.Close()

	id, err := store.ReadRuntimeIdentity(ctx, pool)
	if err != nil {
		return err
	}
	if violations := id.Violations(expectedRole); len(violations) > 0 {
		return fmt.Errorf("privilege guard refused startup: %s", strings.Join(violations, "; "))
	}

	ln, err := net.Listen("tcp", cfg.HTTPAddr)
	if err != nil {
		return fmt.Errorf("listen on HTTP_ADDR: %w", err)
	}

	metrics := observability.NewMetrics()
	metrics.RegisterPool(pool)
	handler := httpapi.NewHandler(httpapi.Deps{
		Logger:  logger,
		Ping:    pool,
		Timeout: cfg.RequestTimeout,
		Service: service.New(pool, service.WithRecorder(metrics)),
		Metrics: metrics,
	})

	logger.Info("api starting", "config", cfg.String(), "listen", ln.Addr().String())
	if err := httpapi.Serve(ctx, ln, handler, shutdownTimeout); err != nil {
		return err
	}
	logger.Info("api stopped")
	return nil
}
