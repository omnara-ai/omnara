package integrationdb

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const generatedDatabasePrefix = "omnara_test_"

var (
	errNonLocalTestDatabase    = errors.New("refusing non-local test database URL")
	errDefaultPortTestDatabase = errors.New("refusing local test database URL without an explicit non-default port")
)

func validateTestDatabaseURL(databaseURL string) error {
	if !strings.HasPrefix(databaseURL, "postgres://") {
		return errNonLocalTestDatabase
	}
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return fmt.Errorf("parse local test database URL: %w", err)
	}
	parsed, err := url.Parse(databaseURL)
	if err != nil {
		return errNonLocalTestDatabase
	}
	if parsed.Port() == "" {
		return errDefaultPortTestDatabase
	}
	conn := cfg.ConnConfig
	for _, target := range append([]*pgconn.FallbackConfig{{Host: conn.Host, Port: conn.Port}}, conn.Fallbacks...) {
		if target.Port == 5432 {
			return errDefaultPortTestDatabase
		}
		if target.Host != "127.0.0.1" && target.Host != "localhost" {
			return errNonLocalTestDatabase
		}
	}
	if parsed.Hostname() == "" || parsed.User.Username() == "" || strings.TrimPrefix(parsed.Path, "/") == "" ||
		conn.Database != "omnara" || conn.User != "omnara" {
		return errNonLocalTestDatabase
	}
	return nil
}

func AssertTestDatabaseURL(t testing.TB, databaseURL string) {
	t.Helper()
	if err := validateTestDatabaseURL(databaseURL); err != nil {
		t.Fatal(err)
	}
}
