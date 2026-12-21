package dbmigrate

import (
	"context"
	"database/sql"
	"testing"
	"testing/fstest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRunPostgresRequiresPositiveTimeout(t *testing.T) {
	err := RunPostgres(context.Background(), "not-used", fstest.MapFS{}, 0)
	require.Error(t, err, "migration timeout error")
	require.Contains(t, err.Error(), "must be positive", "migration timeout error")
}

func TestValidatePostgresVersion(t *testing.T) {
	require.NoError(t, validatePostgresVersion(180000), "validate PostgreSQL 18")
	require.NoError(t, validatePostgresVersion(190001), "validate newer PostgreSQL")
	err := validatePostgresVersion(170006)
	require.Error(t, err, "old PostgreSQL error")
	require.Contains(t, err.Error(), "PostgreSQL 18 or newer is required", "old PostgreSQL error")
}

func TestValidatePostgresEncoding(t *testing.T) {
	require.NoError(t, validatePostgresEncoding("UTF8"), "validate PostgreSQL UTF8 encoding")
	err := validatePostgresEncoding("SQL_ASCII")
	require.Error(t, err, "non-UTF8 PostgreSQL encoding error")
	require.Contains(t, err.Error(), "UTF8 database encoding is required", "non-UTF8 PostgreSQL encoding error")
}

func TestParsePostgresConfigDefaultsAndExplicitPrecedence(t *testing.T) {
	for _, test := range []struct {
		name             string
		databaseURL      string
		applicationName  string
		lockTimeout      string
		useLocalTimeout  bool
		statementTimeout string
	}{
		{
			name:             "defaults",
			databaseURL:      "postgres://user:password@database.invalid/omnara?pool_max_conns=5",
			applicationName:  "omnara-migrate",
			lockTimeout:      "30s",
			useLocalTimeout:  true,
			statementTimeout: "15min",
		},
		{
			name:             "startup options override",
			databaseURL:      "host=database.invalid dbname=omnara options='-c lock_timeout=5s'",
			applicationName:  "omnara-migrate",
			statementTimeout: "15min",
		},
		{
			name: "other startup options preserve the transactional lock default",
			databaseURL: "host=database.invalid dbname=omnara " +
				"options='-c statement_timeout=1h --application-name=operator'",
			lockTimeout:     "30s",
			useLocalTimeout: true,
		},
		{
			name: "mixed case keys do not get duplicate defaults",
			databaseURL: "host=database.invalid dbname=omnara " +
				"LOCK_TIMEOUT=9s Statement_Timeout=31s APPLICATION_NAME=operator",
		},
		{
			name:             "unrelated startup options",
			databaseURL:      "host=database.invalid dbname=omnara options='-c deadlock_timeout=5s'",
			applicationName:  "omnara-migrate",
			lockTimeout:      "30s",
			useLocalTimeout:  true,
			statementTimeout: "15min",
		},
		{
			name: "keyword DSN overrides",
			databaseURL: "host=database.invalid user=user password=password dbname=omnara " +
				"application_name=operator-migrator lock_timeout=7s statement_timeout=11s " +
				"pool_min_conns=2",
			applicationName:  "operator-migrator",
			lockTimeout:      "7s",
			statementTimeout: "11s",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg, useLocalTimeout, err := parsePostgresConfig(test.databaseURL)
			require.NoError(t, err, "parse migration config")
			require.Equal(t, test.useLocalTimeout, useLocalTimeout)
			params := cfg.Config.RuntimeParams
			require.Equal(t, test.applicationName, params["application_name"], "migration runtime params = %+v", params)
			require.Equal(t, test.lockTimeout, params["lock_timeout"], "migration runtime params = %+v", params)
			require.Equal(t, test.statementTimeout, params["statement_timeout"], "migration runtime params = %+v", params)
			_, exists := params["pool_max_conns"]
			require.False(t, exists, "pool_max_conns leaked to PostgreSQL runtime parameters")
			_, exists = params["pool_min_conns"]
			require.False(t, exists, "pool_min_conns leaked to PostgreSQL runtime parameters")
		})
	}
}

func TestRunPostgresRejectsExpiredContextBeforeConnecting(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := RunPostgres(ctx, "postgres://invalid.invalid/omnara", fstest.MapFS{}, time.Minute)
	require.ErrorIs(t, err, context.Canceled, "migration error = %v, want context cancellation", err)
}

func TestDeadlineSessionLockerBoundsDetachedUnlock(t *testing.T) {
	parent, cancelParent := context.WithCancel(context.Background())
	cancelParent()
	detached := context.WithoutCancel(parent)
	if _, hasDeadline := detached.Deadline(); hasDeadline || detached.Err() != nil {
		t.Fatal("test requires a deadline-free detached context")
	}

	delegate := &blockingSessionLocker{}
	locker := deadlineSessionLocker{delegate: delegate, timeout: 20 * time.Millisecond}
	locker.rolledBack.Store(true)
	err := locker.SessionUnlock(detached, nil)
	require.ErrorIs(t, err, context.DeadlineExceeded, "unlock error = %v, want deadline exceeded", err)
	require.False(t, locker.rolledBack.Load(), "failed unlock must prevent retry")
	require.True(t, delegate.unlockHadDeadline, "delegate unlock context had no deadline")
}

type blockingSessionLocker struct {
	unlockHadDeadline bool
}

func (*blockingSessionLocker) SessionLock(context.Context, *sql.Conn) error {
	return nil
}

func (locker *blockingSessionLocker) SessionUnlock(ctx context.Context, _ *sql.Conn) error {
	_, locker.unlockHadDeadline = ctx.Deadline()
	<-ctx.Done()
	return ctx.Err()
}
