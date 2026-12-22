package metrics

import (
	"context"
	"errors"
	"net"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/prometheus/client_golang/prometheus"

	log "github.com/omnara-ai/omnara/observability/wideevent"
)

const (
	SubsystemDB = "db"
)

type dbQueryContextKey struct{}
type dbBatchContextKey struct{}

type dbQueryTrace struct {
	queryName string
	start     time.Time
}

type dbBatchTrace struct {
	firstName string
	lastAt    time.Time
	recorded  int
	failed    bool
}

var (
	_ pgx.QueryTracer = (*DBRecorder)(nil)
	_ pgx.BatchTracer = (*DBRecorder)(nil)
)

type DBRecorder struct {
	queriesTotal  *prometheus.CounterVec
	queryDuration *prometheus.HistogramVec
	now           func() time.Time
}

func NewDBRecorder(set *Set, subsystem string) *DBRecorder {
	m := &DBRecorder{
		queriesTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: set.namespace,
			Subsystem: subsystem,
			Name:      "queries_total",
			Help:      "Total number of database queries.",
		}, []string{"query_name", "result", "error_kind", "error_severity"}),
		queryDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: set.namespace,
			Subsystem: subsystem,
			Name:      "query_duration_seconds",
			Help:      "Database query duration in seconds.",
			Buckets:   prometheus.DefBuckets,
		}, []string{"query_name", "result", "error_kind", "error_severity"}),
		now: time.Now,
	}
	set.MustRegister(m.queriesTotal, m.queryDuration)
	return m
}

func (m *DBRecorder) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	now := m.now()
	return context.WithValue(ctx, dbQueryContextKey{}, dbQueryTrace{
		queryName: log.DBQueryName(data.SQL),
		start:     now,
	})
}

func (m *DBRecorder) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	trace, ok := ctx.Value(dbQueryContextKey{}).(dbQueryTrace)
	if !ok || trace.start.IsZero() {
		return
	}
	m.recordQuery(ctx, trace.queryName, trace.start, m.now().Sub(trace.start), data.CommandTag.RowsAffected(), data.Err)
}

func (m *DBRecorder) TraceBatchStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceBatchStartData) context.Context {
	firstName := "batch"
	if data.Batch != nil && len(data.Batch.QueuedQueries) > 0 {
		firstName = log.DBQueryName(data.Batch.QueuedQueries[0].SQL)
	}
	return context.WithValue(ctx, dbBatchContextKey{}, &dbBatchTrace{
		firstName: firstName,
		lastAt:    m.now(),
	})
}

func (m *DBRecorder) TraceBatchQuery(ctx context.Context, _ *pgx.Conn, data pgx.TraceBatchQueryData) {
	trace, ok := ctx.Value(dbBatchContextKey{}).(*dbBatchTrace)
	if !ok || trace.lastAt.IsZero() {
		return
	}
	now := m.now()
	m.recordQuery(
		ctx, log.DBQueryName(data.SQL), trace.lastAt, now.Sub(trace.lastAt), data.CommandTag.RowsAffected(), data.Err,
	)
	trace.lastAt = now
	trace.recorded++
	if data.Err != nil {
		trace.failed = true
	}
}

func (m *DBRecorder) TraceBatchEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceBatchEndData) {
	trace, ok := ctx.Value(dbBatchContextKey{}).(*dbBatchTrace)
	if !ok || trace.lastAt.IsZero() || data.Err == nil || trace.failed {
		return
	}
	trace.failed = true
	name := batchEndQueryName(trace, data.Err)
	now := m.now()
	m.recordQuery(ctx, name, trace.lastAt, now.Sub(trace.lastAt), 0, data.Err)
}

func batchEndQueryName(trace *dbBatchTrace, err error) string {
	var preErr pgx.ErrPreprocessingBatch
	if errors.As(err, &preErr) && preErr.SQL() != "" {
		return log.DBQueryName(preErr.SQL())
	}
	if trace.recorded == 0 {
		return trace.firstName
	}
	return "batch"
}

func (m *DBRecorder) recordQuery(
	ctx context.Context, queryName string, start time.Time, duration time.Duration, rows int64, err error,
) {
	result, errorKind, errorSeverity := dbQueryResult(err)
	var sqlState, cancelSource string
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) {
			sqlState = pgErr.Code
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
			sqlState == "57014" || errorKind == "driver_timeout" {
			cancelSource = log.DBCancellationSource(ctx)
			if sqlState == "57014" && (ctx.Err() == nil || errorKind == "postgres_statement_timeout") {
				cancelSource = "postgres"
			}
		}
	}
	log.AttachDBQuery(ctx, log.DBQueryTraceRecord{
		Name:          queryName,
		Start:         start,
		Duration:      duration,
		Rows:          rows,
		ErrorKind:     errorKind,
		ErrorSeverity: errorSeverity,
		SQLState:      sqlState,
		CancelSource:  cancelSource,
		Failed:        err != nil,
	})
	labels := []string{queryName, result, errorKind, errorSeverity}
	m.queriesTotal.WithLabelValues(labels...).Inc()
	m.queryDuration.WithLabelValues(labels...).Observe(duration.Seconds())
}

func dbQueryResult(err error) (result string, errorKind string, errorSeverity string) {
	if err == nil {
		return "success", "none", "none"
	}
	if errors.Is(err, context.Canceled) {
		return "error", "context_canceled", "none"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "error", "context_deadline_exceeded", "none"
	}

	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return "error", dbPostgresErrorKind(pgErr), dbPostgresErrorSeverity(pgErr)
	}
	var netErr net.Error
	if pgconn.Timeout(err) || (errors.As(err, &netErr) && netErr.Timeout()) {
		return "error", "driver_timeout", "unknown"
	}
	return "error", "other", "unknown"
}

func dbPostgresErrorKind(pgErr *pgconn.PgError) string {
	if pgErr == nil {
		return "postgres"
	}
	switch pgErr.Code {
	case "57014":
		if pgErr.Message == "canceling statement due to statement timeout" {
			return "postgres_statement_timeout"
		}
		return "postgres_query_canceled"
	case "55P03":
		if pgErr.Message == "canceling statement due to lock timeout" {
			return "postgres_lock_timeout"
		}
		return "postgres_lock_not_available"
	case "40P01":
		return "postgres_deadlock"
	case "40001":
		return "postgres_serialization_failure"
	default:
		return "postgres"
	}
}

func dbPostgresErrorSeverity(pgErr *pgconn.PgError) string {
	if pgErr == nil {
		return "unknown"
	}
	severity := pgErr.SeverityUnlocalized
	if severity == "" {
		severity = pgErr.Severity
	}
	switch strings.ToUpper(severity) {
	case "ERROR":
		return "error"
	case "FATAL":
		return "fatal"
	case "PANIC":
		return "panic"
	case "":
		return "unknown"
	default:
		return "other"
	}
}

func truncate(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	return s[:limit]
}
