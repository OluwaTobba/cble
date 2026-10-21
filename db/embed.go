// Package db embeds the goose migration files so the migrate command ships as a single binary.
package db

import "embed"

// MigrationsFS holds the SQL migrations in db/migrations.
//
//go:embed migrations/*.sql
var MigrationsFS embed.FS
