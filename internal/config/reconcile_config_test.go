package config

import (
	"strings"
	"testing"
)

func TestLoadReconcileAcceptsReadonlyURL(t *testing.T) {
	env := map[string]string{
		"APP_ENV":               "development",
		"DATABASE_READONLY_URL": "postgres://ledger_readonly:secret@postgres:5432/ledger?sslmode=disable",
	}
	c, err := LoadReconcile(fakeEnv(env))
	if err != nil {
		t.Fatalf("LoadReconcile: %v", err)
	}
	if c.ReadonlyURL == "" || c.LogLevel != "info" {
		t.Fatalf("config = %+v", c)
	}
}

func TestLoadReconcileRejectsMissingAndBadValues(t *testing.T) {
	cases := map[string]map[string]string{
		"missing url": {"APP_ENV": "development"},
		"missing env": {"DATABASE_READONLY_URL": "postgres://r@h/db"},
		"wrong scheme": {
			"APP_ENV":               "development",
			"DATABASE_READONLY_URL": "mysql://r@h/db",
		},
		"production without tls": {
			"APP_ENV":               "production",
			"DATABASE_READONLY_URL": "postgres://r@h/db?sslmode=disable",
		},
	}
	for name, env := range cases {
		if _, err := LoadReconcile(fakeEnv(env)); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
}

// A failed load must not echo the DSN, because its error text can reach logs.
func TestLoadReconcileErrorDoesNotEchoDSN(t *testing.T) {
	_, err := LoadReconcile(fakeEnv(map[string]string{
		"APP_ENV":               "development",
		"DATABASE_READONLY_URL": "mysql://ro:topsecret@h/db",
	}))
	if err == nil || strings.Contains(err.Error(), "topsecret") {
		t.Fatalf("error = %v; must not contain the password", err)
	}
}
