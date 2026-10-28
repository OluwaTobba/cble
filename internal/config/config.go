// Package config reads and validates runtime configuration from environment variables.
// Validation fails fast at startup. Secret values are never included in error messages or String output.
package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Environments accepted in APP_ENV.
const (
	EnvDevelopment = "development"
	EnvTest        = "test"
	EnvProduction  = "production"
)

// AuthModeDevelopment is the only auth mode in the MVP. It trusts the X-Customer-ID header and is not authentication.
const AuthModeDevelopment = "development"

// Config holds validated settings. DSNs are secrets.
type Config struct {
	Env            string
	AuthMode       string
	HTTPAddr       string
	DatabaseURL    string // ledger_app, used by cmd/api
	MigrateURL     string // ledger_migrator, used by cmd/migrate only
	LogLevel       string
	DBMaxConns     int32
	RequestTimeout time.Duration
}

// Lookup matches os.LookupEnv so tests can supply a fake environment.
type Lookup func(key string) (string, bool)

// Load reads all variables and validates the subset needed by the API.
// Commands that need the migrator DSN call ValidateMigrate on the result.
func Load(lookup Lookup) (Config, error) {
	var errs []error
	get := func(key string) string {
		v, _ := lookup(key)
		return strings.TrimSpace(v)
	}
	req := func(key string) string {
		v := get(key)
		if v == "" {
			errs = append(errs, fmt.Errorf("%s is required", key))
		}
		return v
	}

	c := Config{
		Env:      req("APP_ENV"),
		AuthMode: req("APP_AUTH_MODE"),
		HTTPAddr: req("HTTP_ADDR"),
		LogLevel: get("LOG_LEVEL"),
	}
	c.DatabaseURL = req("DATABASE_URL")
	c.MigrateURL = get("DATABASE_MIGRATE_URL")

	if c.LogLevel == "" {
		c.LogLevel = "info"
	}

	maxConns, err := parseIntRange(get("DB_MAX_CONNS"), "DB_MAX_CONNS", 10, 1, 100)
	if err != nil {
		errs = append(errs, err)
	}
	c.DBMaxConns = int32(maxConns)

	c.RequestTimeout = 5 * time.Second
	if raw := get("REQUEST_TIMEOUT"); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d < time.Second || d > 60*time.Second {
			errs = append(errs, errors.New("REQUEST_TIMEOUT must be a duration between 1s and 60s"))
		} else {
			c.RequestTimeout = d
		}
	}

	errs = append(errs, c.validateCommon()...)
	if len(errs) > 0 {
		return Config{}, errors.Join(errs...)
	}
	return c, nil
}

// LoadMigrate reads only what the migrate command needs: the environment, log level, and migrator DSN.
// The API variables are not required, and the API never loads the migrator DSN.
func LoadMigrate(lookup Lookup) (Config, error) {
	get := func(key string) string {
		v, _ := lookup(key)
		return strings.TrimSpace(v)
	}
	c := Config{
		Env:        get("APP_ENV"),
		LogLevel:   get("LOG_LEVEL"),
		MigrateURL: get("DATABASE_MIGRATE_URL"),
	}
	if c.LogLevel == "" {
		c.LogLevel = "info"
	}
	var errs []error
	if c.Env == "" {
		errs = append(errs, errors.New("APP_ENV is required"))
	}
	if c.MigrateURL == "" {
		errs = append(errs, errors.New("DATABASE_MIGRATE_URL is required"))
	}
	errs = append(errs, c.validateCommon()...)
	if len(errs) > 0 {
		return Config{}, errors.Join(errs...)
	}
	return c, nil
}

// ReconcileConfig holds what cmd/reconcile needs. The reconcile command connects only as ledger_readonly.
type ReconcileConfig struct {
	Env         string
	LogLevel    string
	ReadonlyURL string // ledger_readonly, used by cmd/reconcile only
}

// LoadReconcile reads the variables cmd/reconcile needs. The role is enforced by the database, not by this package.
func LoadReconcile(lookup Lookup) (ReconcileConfig, error) {
	get := func(key string) string {
		v, _ := lookup(key)
		return strings.TrimSpace(v)
	}
	c := ReconcileConfig{
		Env:         get("APP_ENV"),
		LogLevel:    get("LOG_LEVEL"),
		ReadonlyURL: get("DATABASE_READONLY_URL"),
	}
	if c.LogLevel == "" {
		c.LogLevel = "info"
	}
	var errs []error
	if c.Env == "" {
		errs = append(errs, errors.New("APP_ENV is required"))
	}
	if c.ReadonlyURL == "" {
		errs = append(errs, errors.New("DATABASE_READONLY_URL is required"))
	} else {
		errs = append(errs, validateDSN("DATABASE_READONLY_URL", c.ReadonlyURL, c.Env)...)
	}
	errs = append(errs, Config{Env: c.Env, LogLevel: c.LogLevel}.validateCommon()...)
	if len(errs) > 0 {
		return ReconcileConfig{}, errors.Join(errs...)
	}
	return c, nil
}

func (c Config) validateCommon() []error {
	var errs []error
	switch c.Env {
	case "", EnvDevelopment, EnvTest, EnvProduction:
	default:
		errs = append(errs, fmt.Errorf("APP_ENV must be one of development, test, production"))
	}
	switch c.AuthMode {
	case "":
	case AuthModeDevelopment:
		if c.Env == EnvProduction {
			errs = append(errs, errors.New("APP_AUTH_MODE=development is not allowed when APP_ENV=production"))
		}
	default:
		errs = append(errs, fmt.Errorf("APP_AUTH_MODE must be %q (the only MVP mode)", AuthModeDevelopment))
	}
	if c.HTTPAddr != "" {
		if _, port, err := net.SplitHostPort(c.HTTPAddr); err != nil || port == "" {
			errs = append(errs, errors.New("HTTP_ADDR must be host:port, for example :8080"))
		}
	}
	switch c.LogLevel {
	case "debug", "info", "warn", "error":
	default:
		errs = append(errs, errors.New("LOG_LEVEL must be one of debug, info, warn, error"))
	}
	if c.DatabaseURL != "" {
		errs = append(errs, validateDSN("DATABASE_URL", c.DatabaseURL, c.Env)...)
	}
	if c.MigrateURL != "" {
		errs = append(errs, validateDSN("DATABASE_MIGRATE_URL", c.MigrateURL, c.Env)...)
	}
	return errs
}

// validateDSN checks scheme and, in production, that TLS is not disabled. It never echoes the DSN.
func validateDSN(name, dsn, env string) []error {
	u, err := url.Parse(dsn)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		return []error{fmt.Errorf("%s must be a postgres:// URL", name)}
	}
	if env == EnvProduction && u.Query().Get("sslmode") == "disable" {
		return []error{fmt.Errorf("%s must not disable TLS when APP_ENV=production", name)}
	}
	return nil
}

func parseIntRange(raw, name string, def, min, max int) (int, error) {
	if raw == "" {
		return def, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < min || n > max {
		return 0, fmt.Errorf("%s must be an integer between %d and %d", name, min, max)
	}
	return n, nil
}

// String returns a representation with DSNs redacted.
func (c Config) String() string {
	return fmt.Sprintf("env=%s auth=%s addr=%s log=%s pool=%d timeout=%s database=[redacted] migrate=[redacted]",
		c.Env, c.AuthMode, c.HTTPAddr, c.LogLevel, c.DBMaxConns, c.RequestTimeout)
}
