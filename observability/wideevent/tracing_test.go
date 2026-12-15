package wideevent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestTracingFlushesFlattenedRecordsAndAggregates(t *testing.T) {
	var buf bytes.Buffer
	ctx := WithLogger(context.Background(), testLogger(&buf))
	event := NewEvent(ctx, "test.event")
	ctx = WithEvent(ctx, event)

	AttachDBQuery(ctx, DBQueryTraceRecord{
		Name:     "GetAgent",
		Start:    event.started,
		Duration: 12 * time.Millisecond,
		Rows:     1,
	})
	AttachDBQuery(ctx, DBQueryTraceRecord{
		Name:      "InsertAgent",
		Start:     event.started.Add(12 * time.Millisecond),
		Duration:  30 * time.Millisecond,
		Rows:      0,
		Failed:    true,
		ErrorKind: "postgres",
	})
	AttachHTTPRequest(ctx, HTTPRequestTraceRecord{
		Method:   "POST",
		Host:     "api.anthropic.com",
		Start:    event.started,
		Duration: 38 * time.Millisecond,
	})
	AttachHTTPRequest(ctx, HTTPRequestTraceRecord{
		Method:   "POST",
		Host:     "api.anthropic.com",
		Start:    event.started.Add(38 * time.Millisecond),
		Duration: 4180 * time.Millisecond,
	})

	event.Done(context.Background())
	record := oneRecord(t, &buf)
	_, ok := record["db.queries.1.request_canceled"]
	require.False(t, ok, "non-HTTP event must not emit request_canceled")

	for key, want := range map[string]any{
		"db.queries.count":                 2,
		"db.queries.truncated_count":       0,
		"db.queries.0.name":                "GetAgent",
		"db.queries.1.error_kind":          "postgres",
		"db.queries.duration_ms_sum":       int64(42),
		"db.queries.duration_ms_max":       int64(30),
		"db.queries.rows_sum":              int64(1),
		"db.queries.error_count":           1,
		"http.subrequests.count":           2,
		"http.subrequests.truncated_count": 0,
		"http.subrequests.0.method":        "POST",
		"http.subrequests.1.total_ms":      int64(4180),
		"http.subrequests.total_ms_sum":    int64(4218),
		"http.subrequests.total_ms_max":    int64(4180),
		"http.subrequests.error_count":     0,
	} {
		assertDecodedField(t, record, key, want)
	}
}

func TestTracingCapsFlattenedRecordsAndKeepsAggregates(t *testing.T) {
	var buf bytes.Buffer
	ctx := WithLogger(context.Background(), testLogger(&buf))
	event := NewEvent(ctx, "test.event")
	ctx = WithEvent(ctx, event)

	const total = maxDBTraceRecords + 50
	for i := range total {
		AttachDBQuery(ctx, DBQueryTraceRecord{
			Name:     "Query",
			Start:    event.started.Add(time.Duration(i) * time.Millisecond),
			Duration: time.Duration(i+1) * time.Millisecond,
			Rows:     1,
		})
	}

	event.Done(context.Background())
	record := oneRecord(t, &buf)

	for key, want := range map[string]any{
		"db.queries.count":           total,
		"db.queries.truncated_count": 50,
		"db.queries.duration_ms_sum": int64(total * (total + 1) / 2),
		"db.queries.duration_ms_max": int64(total),
		"db.queries.rows_sum":        int64(total),
	} {
		assertDecodedField(t, record, key, want)
	}
	_, ok := record[fmt.Sprintf("db.queries.%d.name", maxDBTraceRecords-1)]
	require.True(t, ok, "expected last emitted query field in %+v", record)
	_, ok = record[fmt.Sprintf("db.queries.%d.name", maxDBTraceRecords)]
	require.False(t, ok, "query past emission cap was logged: %+v", record)
}

func TestTracingNoopWithoutEvent(t *testing.T) {
	ctx := context.Background()
	AttachDBQuery(ctx, DBQueryTraceRecord{Name: "NoEvent", Duration: time.Millisecond})

	var buf bytes.Buffer
	ctx = WithLogger(context.Background(), testLogger(&buf))
	event := NewEvent(ctx, "test.event")
	ctx = WithEvent(ctx, event)

	AttachHTTPRequest(ctx, HTTPRequestTraceRecord{Host: "a", Duration: time.Millisecond})
	AttachHTTPRequest(ctx, HTTPRequestTraceRecord{Host: "b", Duration: 2 * time.Millisecond})

	event.Done(context.Background())
	record := oneRecord(t, &buf)
	assertDecodedField(t, record, "http.subrequests.count", 2)
	assertDecodedField(t, record, "http.subrequests.total_ms_sum", int64(3))
}

func TestTracingNoFieldsWhenNoRecords(t *testing.T) {
	var buf bytes.Buffer
	ctx := WithLogger(context.Background(), testLogger(&buf))
	event := NewEvent(ctx, "test.event")

	event.Done(context.Background())
	record := oneRecord(t, &buf)
	for _, key := range []string{"db.queries.count", "http.subrequests.count"} {
		_, ok := record[key]
		require.False(t, ok, "expected no %s field when no records attached; got %+v", key, record)
	}
}

func assertDecodedField(t *testing.T, record map[string]any, key string, want any) {
	t.Helper()
	got, ok := record[key]
	require.True(t, ok, "missing field %q in record: %+v", key, record)
	switch w := want.(type) {
	case int:
		if g, ok := got.(float64); !ok || int(g) != w {
			t.Fatalf("field %q = %v (%T), want %d", key, got, got, w)
		}
	case int64:
		if g, ok := got.(float64); !ok || int64(g) != w {
			t.Fatalf("field %q = %v (%T), want %d", key, got, got, w)
		}
	default:
		if got != want {
			t.Fatalf("field %q = %v, want %v", key, got, want)
		}
	}
}

func TestDBTracingPrioritizesFailuresWithinCap(t *testing.T) {
	const successCount = maxDBTraceRecords + 5
	for _, failureCount := range []int{1, 3, maxDBTraceRecords + 1} {
		t.Run(fmt.Sprint(failureCount), func(t *testing.T) {
			var buf bytes.Buffer
			ctx := WithLogger(t.Context(), testLogger(&buf))
			event := NewEvent(ctx, "test.event")
			ctx = WithEvent(ctx, event)
			for i := range successCount + failureCount {
				record := DBQueryTraceRecord{Name: fmt.Sprintf("Query%d", i), Duration: time.Millisecond}
				if i >= successCount {
					record.Failed = true
					record.ErrorKind = "postgres"
					record.SQLState = "23505"
				}
				AttachDBQuery(ctx, record)
			}
			event.Done(ctx)
			record := oneRecord(t, &buf)
			assertDecodedField(t, record, "db.queries.count", successCount+failureCount)
			assertDecodedField(t, record, "db.queries.error_count", failureCount)
			assertDecodedField(t, record, "db.queries.truncated_count", 5+failureCount)
			assertDecodedField(t, record, "db.queries.duration_ms_sum", int64(successCount+failureCount))
			successes := maxDBTraceRecords - min(failureCount, maxDBTraceRecords)
			for i := range maxDBTraceRecords {
				query := i
				if i >= successes {
					query = successCount + i - successes
				}
				assertDecodedField(t, record, fmt.Sprintf("db.queries.%d.name", i), fmt.Sprintf("Query%d", query))
			}
			_, ok := record[fmt.Sprintf("db.queries.%d.name", maxDBTraceRecords)]
			require.False(t, ok, "query cap exceeded")
		})
	}
}

func TestDBCancellationSource(t *testing.T) {
	for _, tt := range []struct {
		cause error
		want  string
	}{
		{ErrSSEShutdown, "sse_shutdown"},
		{ErrSocketClosed, "socket_closed"},
		{ErrSocketFailure, "socket_failure"},
		{ErrSocketTimeout, "socket_timeout"},
		{context.DeadlineExceeded, "context_deadline"},
		{context.Canceled, "unknown"},
		{errors.New("private cause"), "unknown"},
	} {
		t.Run(tt.want, func(t *testing.T) {
			ctx, cancel := context.WithCancelCause(t.Context())
			cancel(tt.cause)
			require.Equal(t, tt.want, DBCancellationSource(ctx), "source")
			require.Equal(t, "unknown", DBCancellationSource(context.WithoutCancel(ctx)), "detached source")
		})
	}
}

func TestDBQueryName(t *testing.T) {
	tests := []struct {
		name string
		sql  string
		want string
	}{
		{name: "sqlc query", sql: "-- name: GetAgent :one\nSELECT id FROM agents", want: "GetAgent"},
		{name: "leading whitespace", sql: "\n\t-- name: InsertAgent :one\nINSERT INTO agents", want: "InsertAgent"},
		{name: "plain sql", sql: "SELECT 1", want: "unknown"},
		{name: "begin with options", sql: "begin isolation level serializable read write", want: "begin"},
		{name: "commit", sql: "COMMIT", want: "commit"},
		{name: "rollback to savepoint", sql: "rollback to savepoint sp_1", want: "rollback"},
		{name: "savepoint", sql: "savepoint sp_1", want: "savepoint"},
		{name: "release savepoint", sql: "release savepoint sp_1", want: "release"},
		{name: "set", sql: "SET LOCAL statement_timeout = '3s'", want: "unknown"},
		{name: "empty", sql: "", want: "unknown"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, DBQueryName(tt.sql), "DBQueryName()")
		})
	}
}

func TestTracingBuffersAtMostCapRecords(t *testing.T) {
	var buf bytes.Buffer
	ctx := WithLogger(t.Context(), testLogger(&buf))
	ctx, event := Start(ctx, "test.event")
	for i := range 1000 {
		AttachDBQuery(ctx, DBQueryTraceRecord{Name: fmt.Sprintf("Query%d", i), Rows: 1, Failed: i%100 == 99})
		AttachHTTPRequest(ctx, HTTPRequestTraceRecord{Method: "GET", Path: fmt.Sprintf("/%d", i)})
	}
	require.Len(t, event.dbQueries, maxDBTraceRecords, "kept db")
	require.Len(t, event.httpReqs, maxHTTPTraceRecords, "kept http")

	event.Done(ctx)

	record := oneRecord(t, &buf)
	assertDecodedField(t, record, "db.queries.count", 1000)
	assertDecodedField(t, record, "db.queries.error_count", 10)
	assertDecodedField(t, record, "db.queries.rows_sum", int64(1000))
	assertDecodedField(t, record, fmt.Sprintf("db.queries.%d.name", maxDBTraceRecords-1), "Query999")
	assertDecodedField(t, record, "http.subrequests.count", 1000)
	assertDecodedField(t, record, "http.subrequests.truncated_count", 1000-maxHTTPTraceRecords)
}
