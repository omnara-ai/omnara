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

func (p *Pool) BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error) {
	tx, err := p.pool.BeginTx(ctx, opts)
	if err != nil {
		return nil, wrapQueryError(ctx.Err, "begin", err)
	}
	return queryTx{Tx: tx}, nil
}

func (p *Pool) SendBatch(ctx context.Context, b *pgx.Batch) pgx.BatchResults {
	//nolint:omnaralint // Wraps pgx batch errors with redaction and timeout handling.
	return wrapBatchResults(ctx.Err, b, p.pool.SendBatch(ctx, b))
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

func (tx queryTx) SendBatch(ctx context.Context, b *pgx.Batch) pgx.BatchResults {
	//nolint:omnaralint // Wraps pgx batch errors with redaction and timeout handling.
	return wrapBatchResults(ctx.Err, b, tx.Tx.SendBatch(ctx, b))
}

func wrapBatchResults(ctxErr func() error, b *pgx.Batch, results pgx.BatchResults) pgx.BatchResults {
	var sqls []string
	if b != nil {
		sqls = make([]string, len(b.QueuedQueries))
		for i, q := range b.QueuedQueries {
			sqls[i] = q.SQL
		}
	}
	return &queryBatchResults{results: results, sqls: sqls, ctxErr: ctxErr}
}

type queryBatchResults struct {
	results pgx.BatchResults
	sqls    []string
	index   int
	ctxErr  func() error
}

func (r *queryBatchResults) nextSQL() string {
	sql := "batch"
	if r.index < len(r.sqls) {
		sql = r.sqls[r.index]
	}
	r.index++
	return sql
}

func (r *queryBatchResults) closeSQL() string {
	if r.index > 0 && r.index-1 < len(r.sqls) {
		return r.sqls[r.index-1]
	}
	if len(r.sqls) > 0 {
		return r.sqls[0]
	}
	return "batch"
}

func (r *queryBatchResults) Exec() (pgconn.CommandTag, error) {
	sql := r.nextSQL()
	tag, err := r.results.Exec()
	return tag, wrapQueryError(r.ctxErr, sql, err)
}

func (r *queryBatchResults) Query() (pgx.Rows, error) {
	sql := r.nextSQL()
	rows, err := r.results.Query() //nolint:rowserrcheck // Callers own and check the returned pgx.Rows.
	return queryRows{Rows: rows, sql: sql, ctxErr: r.ctxErr}, wrapQueryError(r.ctxErr, sql, err)
}

func (r *queryBatchResults) QueryRow() pgx.Row {
	sql := r.nextSQL()
	return queryRow{Row: r.results.QueryRow(), sql: sql, ctxErr: r.ctxErr}
}

func (r *queryBatchResults) Close() error {
	return wrapQueryError(r.ctxErr, r.closeSQL(), r.results.Close())
}

func (r *queryBatchResults) Tx() pgx.Tx {
	tx := r.results.Tx()
	if tx == nil {
		return nil
	}
	return queryTx{Tx: tx}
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
	// pgx fails a whole batch when it cannot prepare or encode one statement.
	var preprocessing pgx.ErrPreprocessingBatch
	if errors.As(err, &preprocessing) && preprocessing.SQL() != "" {
		sql = preprocessing.SQL()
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
