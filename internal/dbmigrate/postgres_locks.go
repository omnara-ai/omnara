package dbmigrate

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
)

type migrationConnector struct {
	driver.Connector
	useLocalTimeout bool
}

func (c migrationConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	pg, ok := conn.(*stdlib.Conn)
	if !ok {
		_ = conn.Close()
		return nil, fmt.Errorf("unexpected migration connection type %T", conn)
	}
	return &migrationConn{Conn: pg, useLocalTimeout: c.useLocalTimeout}, nil
}

type migrationConn struct {
	*stdlib.Conn
	useLocalTimeout bool
	locker          *deadlineSessionLocker
}

func (c *migrationConn) ResetSession(ctx context.Context) error {
	c.locker = nil
	return c.Conn.ResetSession(ctx)
}

func (c *migrationConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	tx, err := c.Conn.BeginTx(ctx, opts)
	if err != nil || c.locker == nil {
		return tx, err
	}
	c.locker.rolledBack.Store(false)
	if c.useLocalTimeout {
		if _, err := c.ExecContext(ctx, "SET LOCAL lock_timeout = '"+transactionalLockTimeout+"'", nil); err != nil {
			return nil, errors.Join(err, tx.Rollback())
		}
	}
	return migrationTx{Tx: tx, locker: c.locker}, nil
}

type migrationTx struct {
	driver.Tx
	locker *deadlineSessionLocker
}

func (tx migrationTx) Rollback() error {
	err := tx.Tx.Rollback()
	tx.locker.rolledBack.Store(err == nil)
	return err
}

func applyWithLockRetry(ctx context.Context, provider *goose.Provider, locker *deadlineSessionLocker) error {
	const maxAttempts = 3
	var version int64
	var attempt int
	for {
		locker.rolledBack.Store(false)
		_, err := provider.Up(ctx)
		var failed *goose.PartialError
		var pgErr *pgconn.PgError
		if err == nil || !locker.rolledBack.Load() ||
			!errors.As(err, &failed) || !errors.As(failed.Err, &pgErr) || pgErr.Code != "55P03" {
			return err
		}
		if version != failed.Failed.Source.Version {
			version = failed.Failed.Source.Version
			attempt = 0
		}
		attempt++
		if attempt >= maxAttempts {
			return err
		}
		backoff := time.Duration(attempt) * 5 * time.Second
		select {
		case <-ctx.Done():
			return errors.Join(ctx.Err(), err)
		case <-time.After(backoff + rand.N(backoff/2)):
		}
	}
}
