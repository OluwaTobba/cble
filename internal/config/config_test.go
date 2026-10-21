package config

import (
	"strings"
	"testing"
	"time"
)

func fakeEnv(m map[string]string) Lookup {
	return func(k string) (string, bool) {
		v, ok := m[k]
		return v, ok
	}
}

func validEnv() map[string]string {
	return map[string]string{
		"APP_ENV":       "development",
		"APP_AUTH_MODE": "development",
		"HTTP_ADDR":     ":8080",
		"DATABASE_URL":  "postgres://ledger_app:secret@localhost:5433/ledger?sslmode=disable",
		"LOG_LEVEL":     "info",
	}
}

func TestLoadValidDefaults(t *testing.T) {
	c, err := Load(fakeEnv(validEnv()))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.DBMaxConns != 10 {
		t.Errorf("DBMaxConns default = %d, want 10", c.DBMaxConns)
	}
	if c.RequestTimeout != 5*time.Second {
		t.Errorf("RequestTimeout default = %s, want 5s", c.RequestTimeout)
	}
}

func TestLoadRules(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(m map[string]string)
		wantErr string // substring; empty means must succeed
	}{
		{"missing APP_ENV", func(m map[string]string) { delete(m, "APP_ENV") }, "APP_ENV is required"},
		{"missing DATABASE_URL", func(m map[string]string) { delete(m, "DATABASE_URL") }, "DATABASE_URL is required"},
		{"unknown APP_ENV", func(m map[string]string) { m["APP_ENV"] = "staging" }, "APP_ENV must be one of"},
		{"production with development auth", func(m map[string]string) {
			m["APP_ENV"] = "production"
			m["DATABASE_URL"] = "postgres://ledger_app@db/ledger?sslmode=require"
		}, "not allowed when APP_ENV=production"},
		{"unsupported auth mode", func(m map[string]string) { m["APP_AUTH_MODE"] = "jwt" }, "APP_AUTH_MODE must be"},
		{"bad HTTP_ADDR", func(m map[string]string) { m["HTTP_ADDR"] = "8080" }, "HTTP_ADDR must be host:port"},
		{"bad LOG_LEVEL", func(m map[string]string) { m["LOG_LEVEL"] = "trace" }, "LOG_LEVEL must be"},
		{"DB_MAX_CONNS too high", func(m map[string]string) { m["DB_MAX_CONNS"] = "101" }, "DB_MAX_CONNS must be"},
		{"DB_MAX_CONNS not a number", func(m map[string]string) { m["DB_MAX_CONNS"] = "ten" }, "DB_MAX_CONNS must be"},
		{"REQUEST_TIMEOUT too short", func(m map[string]string) { m["REQUEST_TIMEOUT"] = "100ms" }, "REQUEST_TIMEOUT must be"},
		{"DATABASE_URL wrong scheme", func(m map[string]string) { m["DATABASE_URL"] = "mysql://x" }, "must be a postgres:// URL"},
		{"valid explicit pool and timeout", func(m map[string]string) {
			m["DB_MAX_CONNS"] = "25"
			m["REQUEST_TIMEOUT"] = "10s"
		}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := validEnv()
			tc.mutate(m)
			_, err := Load(fakeEnv(m))
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestProductionRequiresTLSForDSN(t *testing.T) {
	m := validEnv()
	m["APP_ENV"] = "production"
	m["APP_AUTH_MODE"] = ""
	m["DATABASE_URL"] = "postgres://ledger_app@db/ledger?sslmode=disable"
	_, err := Load(fakeEnv(m))
	if err == nil || !strings.Contains(err.Error(), "must not disable TLS") {
		t.Fatalf("error = %v, want TLS refusal", err)
	}
}

func TestErrorsNeverEchoDSNPassword(t *testing.T) {
	m := validEnv()
	m["DATABASE_URL"] = "mysql://ledger_app:TOPSECRET@db/ledger"
	_, err := Load(fakeEnv(m))
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), "TOPSECRET") {
		t.Fatalf("error leaks password: %v", err)
	}
}

func TestLoadMigrateRequiresMigratorDSNOnly(t *testing.T) {
	// Migrate does not need the API variables, so only APP_ENV and the migrator DSN are present.
	env := map[string]string{"APP_ENV": "development"}
	if _, err := LoadMigrate(fakeEnv(env)); err == nil || !strings.Contains(err.Error(), "DATABASE_MIGRATE_URL is required") {
		t.Fatalf("error = %v, want migrator DSN required", err)
	}
	env["DATABASE_MIGRATE_URL"] = "postgres://ledger_migrator:x@localhost:5433/ledger?sslmode=disable"
	c, err := LoadMigrate(fakeEnv(env))
	if err != nil {
		t.Fatalf("LoadMigrate: %v", err)
	}
	if c.DatabaseURL != "" {
		t.Fatal("migrate config must not load the application DSN")
	}
}

func TestLoadMigrateRefusesPlaintextInProduction(t *testing.T) {
	env := map[string]string{
		"APP_ENV":              "production",
		"DATABASE_MIGRATE_URL": "postgres://ledger_migrator@db/ledger?sslmode=disable",
	}
	if _, err := LoadMigrate(fakeEnv(env)); err == nil || !strings.Contains(err.Error(), "must not disable TLS") {
		t.Fatalf("error = %v, want TLS refusal", err)
	}
}

func TestStringRedactsDSNs(t *testing.T) {
	c, err := Load(fakeEnv(validEnv()))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	s := c.String()
	if strings.Contains(s, "secret") || strings.Contains(s, "ledger_app") {
		t.Fatalf("String leaks DSN: %s", s)
	}
}
