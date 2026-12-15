package storeutil

import (
	"context"
	"errors"
	"fmt"
	"net"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	log "github.com/omnara-ai/omnara/observability/wideevent"
)

type Pool struct {
	queryDB
	pool *pgxpool.Pool
}

func WrapPool(pool *pgxpool.Pool) *Pool {
	return &Pool{queryDB: queryDB{db: pool}, pool: pool}
}

func (p *Pool) UnpreparedReads() dbsqlc.DBTX {
	if p.pool == nil {
		return p
	}
	config := p.pool.Config().ConnConfig
	if config.DefaultQueryExecMode != pgx.QueryExecModeCacheStatement {
		return p
	}
	mode := pgx.QueryExecModeCacheDescribe
	if config.DescriptionCacheCapacity == 0 {
		mode = pgx.QueryExecModeDescribeExec
	}
	return unpreparedReads{Pool: p, mode: mode}
}

type unpreparedReads struct {
	*Pool
	mode pgx.QueryExecMode
}

func (db unpreparedReads) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	return db.Pool.Query(ctx, sql, append([]any{db.mode}, args...)...)
}

func (db unpreparedReads) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return db.Pool.QueryRow(ctx, sql, append([]any{db.mode}, args...)...)
}

func (p *Pool) BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error) {
	tx, err := p.pool.BeginTx(ctx, opts)
	if err != nil {
		return nil, wrapQueryError(ctx.Err, "begin", err)
	}
	return queryTx{Tx: tx}, nil
}

type queryDB struct {
	db dbsqlc.DBTX
}

func (db queryDB) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	tag, err := db.db.Exec(ctx, sql, args...)
	return tag, wrapQueryError(ctx.Err, sql, err)
}

func (db queryDB) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	rows, err := db.db.Query(ctx, sql, args...)
	return queryRows{Rows: rows, sql: sql, ctxErr: ctx.Err}, wrapQueryError(ctx.Err, sql, err)
}

func (db queryDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return queryRow{Row: db.db.QueryRow(ctx, sql, args...), sql: sql, ctxErr: ctx.Err}
}

type queryTx struct {
	pgx.Tx
}

func (tx queryTx) Begin(ctx context.Context) (pgx.Tx, error) {
	nested, err := tx.Tx.Begin(ctx)
	if err != nil {
		return nil, wrapQueryError(ctx.Err, "begin", err)
	}
	return queryTx{Tx: nested}, nil
}

func (tx queryTx) Commit(ctx context.Context) error {
	return storeerr.WrapQuery("commit", tx.Tx.Commit(ctx))
}

func (tx queryTx) Rollback(ctx context.Context) error {
	return storeerr.WrapQuery("rollback", tx.Tx.Rollback(ctx))
}

func (tx queryTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	return (queryDB{db: tx.Tx}).Exec(ctx, sql, args...)
}

func (tx queryTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	return (queryDB{db: tx.Tx}).Query(ctx, sql, args...)
}

func (tx queryTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return (queryDB{db: tx.Tx}).QueryRow(ctx, sql, args...)
}

type queryRow struct {
	pgx.Row
	sql    string
	ctxErr func() error
}

func (row queryRow) Scan(dest ...any) error {
	return wrapQueryError(row.ctxErr, row.sql, row.Row.Scan(dest...))
}

type queryRows struct {
	pgx.Rows
	sql    string
	ctxErr func() error
}

func (rows queryRows) Scan(dest ...any) error {
	return wrapQueryError(rows.ctxErr, rows.sql, rows.Rows.Scan(dest...))
}

func (rows queryRows) Err() error {
	return wrapQueryError(rows.ctxErr, rows.sql, rows.Rows.Err())
}

func wrapQueryError(ctxErr func() error, sql string, err error) error {
	if err == nil {
		return nil
	}
	err = storeerr.WrapQuery(log.DBQueryName(sql), err)
	var timeout net.Error
	var connectErr *pgconn.ConnectError
	if errors.Is(ctxErr(), context.Canceled) && !errors.As(err, &connectErr) &&
		errors.As(err, &timeout) && timeout.Timeout() {
		return fmt.Errorf("%s: %w", err.Error(), context.Canceled)
	}
	return err
}
