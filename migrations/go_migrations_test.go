package migrations_test

import (
	"os"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	schemamigrations "github.com/omnara-ai/omnara/migrations"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"
)

func TestGoMigrationsMatchDirectory(t *testing.T) {
	config, err := pgx.ParseConfig("postgres://unused@localhost/unused?sslmode=disable")
	require.NoError(t, err)
	db := stdlib.OpenDB(*config)
	t.Cleanup(func() { _ = db.Close() })

	_, err = goose.NewProvider(goose.DialectPostgres, db, os.DirFS("."), goose.WithDisableGlobalRegistry(true),
		goose.WithGoMigrations(schemamigrations.GoMigrations()...))
	require.NoError(t, err, "construct scoped migration provider")
}
