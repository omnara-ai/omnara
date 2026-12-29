package metrics

import (
	"context"
	"errors"
	"net"
	"slices"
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
	names   []string
	start   time.Time
	queries []log.DBQueryTraceRecord
	err     error
	ended   bool
}

var (
	_ pgx.QueryTracer = (*DBRecorder)(nil)
	_ pgx.BatchTracer = (*DBRecorder)(nil)
)

type DBRecorder struct {
	queriesTotal  *prometheus.CounterVec
	queryDuration *prometheus.HistogramVec
	batchDuration *prometheus.HistogramVec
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
			Help:      "Duration in seconds of database queries sent on their own.",
			Buckets:   prometheus.DefBuckets,
		}, []string{"query_name", "result", "error_kind", "error_severity"}),
		batchDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: set.namespace,
			Subsystem: subsystem,
			Name:      "batch_duration_seconds",
			Help:      "Duration in seconds of database query batches.",
			Buckets:   prometheus.DefBuckets,
		}, []string{"result", "error_kind", "error_severity"}),
		now: time.Now,
	}
	set.MustRegister(m.queriesTotal, m.queryDuration, m.batchDuration)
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
	record := m.countQuery(ctx, trace.queryName, trace.start, data.CommandTag.RowsAffected(), data.Err)
	record.Duration = m.now().Sub(trace.start)
	log.AttachDBQuery(ctx, record)
	labels := append([]string{trace.queryName}, dbQueryLabels(data.Err)...)
	m.queryDuration.WithLabelValues(labels...).Observe(record.Duration.Seconds())
}

func (m *DBRecorder) TraceBatchStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceBatchStartData) context.Context {
	trace := &dbBatchTrace{start: m.now()}
	if data.Batch != nil {
		for _, query := range data.Batch.QueuedQueries {
			trace.names = append(trace.names, log.DBQueryName(query.SQL))
		}
	}
	return context.WithValue(ctx, dbBatchContextKey{}, trace)
}

func (m *DBRecorder) TraceBatchQuery(ctx context.Context, _ *pgx.Conn, data pgx.TraceBatchQueryData) {
	trace, ok := ctx.Value(dbBatchContextKey{}).(*dbBatchTrace)
	if !ok {
		return
	}
	m.countBatchQuery(ctx, trace, log.DBQueryName(data.SQL), data.CommandTag.RowsAffected(), data.Err)
}

// TraceBatchEnd times the batch as a whole. Postgres can hold back every result
// until the batch finishes, so the gaps between results do not time statements.
// pgx can call it twice for a batch that fails before its first result.
func (m *DBRecorder) TraceBatchEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceBatchEndData) {
	trace, ok := ctx.Value(dbBatchContextKey{}).(*dbBatchTrace)
	if !ok || trace.ended {
		return
	}
	trace.ended = true
	duration := m.now().Sub(trace.start)
	if data.Err != nil && trace.err == nil {
		m.countBatchQuery(ctx, trace, batchEndQueryName(trace, data.Err), 0, data.Err)
	}
	log.AttachDBBatch(ctx, log.DBBatchTraceRecord{
		Name: batchName(trace.names), Duration: duration, Queries: trace.queries,
	})
	m.batchDuration.WithLabelValues(dbQueryLabels(trace.err)...).Observe(duration.Seconds())
}

func (m *DBRecorder) countBatchQuery(ctx context.Context, trace *dbBatchTrace, name string, rows int64, err error) {
	trace.queries = append(trace.queries, m.countQuery(ctx, name, trace.start, rows, err))
	if trace.err == nil {
		trace.err = err
	}
}

func batchEndQueryName(trace *dbBatchTrace, err error) string {
	var preErr pgx.ErrPreprocessingBatch
	if errors.As(err, &preErr) && preErr.SQL() != "" {
		return log.DBQueryName(preErr.SQL())
	}
	if len(trace.queries) == 0 && len(trace.names) > 0 {
		return trace.names[0]
	}
	return "batch"
}

// batchName lists the distinct statements, so repeats do not multiply names.
func batchName(names []string) string {
	var distinct []string
	for _, name := range names {
		if !slices.Contains(distinct, name) {
			distinct = append(distinct, name)
		}
	}
	return "batch(" + strings.Join(distinct, ",") + ")"
}

func (m *DBRecorder) countQuery(
	ctx context.Context, queryName string, start time.Time, rows int64, err error,
) log.DBQueryTraceRecord {
	labels := dbQueryLabels(err)
	errorKind, errorSeverity := labels[1], labels[2]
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
	m.queriesTotal.WithLabelValues(append([]string{queryName}, labels...)...).Inc()
	return log.DBQueryTraceRecord{
		Name:          queryName,
		Start:         start,
		Rows:          rows,
		ErrorKind:     errorKind,
		ErrorSeverity: errorSeverity,
		SQLState:      sqlState,
		CancelSource:  cancelSource,
		Failed:        err != nil,
	}
}

func dbQueryLabels(err error) []string {
	result, errorKind, errorSeverity := dbQueryResult(err)
	return []string{result, errorKind, errorSeverity}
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
