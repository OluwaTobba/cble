package store

import (
	"context"
	"strings"
	"testing"
	"time"
)

const testSecret = "s3cr3t-pw-do-not-print"

// TestPoolErrorsDoNotEchoPassword: neither a malformed URL nor an unreachable server produces an error that contains
// the password. Startup errors are printed to stderr, so this is the secret-leak path for connection settings.
func TestPoolErrorsDoNotEchoPassword(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	_, err := NewPool(ctx, "postgres://ledger_app:"+testSecret+"@host with spaces:notaport/ledger", 2, SessionOptions{})
	if err == nil {
		t.Fatal("malformed URL accepted")
	}
	if strings.Contains(err.Error(), testSecret) {
		t.Fatalf("parse error leaks the password: %v", err)
	}

	// Port 1 on localhost refuses the connection immediately.
	pool, err := NewPool(ctx, "postgres://ledger_app:"+testSecret+"@127.0.0.1:1/ledger?sslmode=disable", 2, SessionOptions{})
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	defer pool.Close()
	err = pool.Ping(ctx)
	if err == nil {
		t.Fatal("ping to a closed port succeeded")
	}
	if strings.Contains(err.Error(), testSecret) {
		t.Fatalf("connection error leaks the password: %v", err)
	}
}
